# grpcx

k8s微服务通信方案，传输层transport部分源码来自k8s容器运行时containerd中的ttrpc，兼容 gRPC API。

## 特点
- 兼容 `grpc.ClientConnInterface` 和 `grpc.ServiceDesc`
- 面向 K8s 微服务设计
- 连接池
- 负载均衡默认交给 K8s（DNS 只用于连接池定容）
- 健康检查
- 元数据传递 `metadata.MD`
- 低延迟 1MB echo 在 Intel i5-14600KF (Linux) 单连接 1–256 并行 worker 下平均延迟 0.70–1.00 毫秒（gRPC 1.56–1.72 毫秒）
- 高性能 1MB 领先 1.56x–2.44x；1KB/5KB 在 16 workers 以内领先 1.20x–1.74x，32 workers 以上互有胜负（1KB 0.83x–0.98x，5KB 1.02x–1.05x）

## 负载均衡：默认交给 K8s

grpcx 不做请求级调度，负载均衡默认由 K8s 完成：

- **连接池定容看 DNS**：客户端把服务名解析成几个地址，就建几条连接；解析为空不建池，直接返回 `Unavailable`。
- **落到哪个 Pod 由 K8s 决定**：连接建立时由 kube-proxy 在 Service 上分发，grpcx 不按 IP 定向拨号，也不在应用层再挑一次 Pod。
- **健康检查只补数量**：keepalive 周期里 ping 失败的后端会被摘除并补拨，补拨的目标只是让连接数回到解析到的地址数量。

要让连接池跟着 Pod 数量伸缩，用 Headless Service，DNS 直接返回各 Pod 的 IP；普通 ClusterIP Service 的 DNS 通常只返回一个 ClusterIP，此时连接池就是 1 条，Pod 之间的分摊完全依赖 kube-proxy 的连接级分发。

### 帧格式

| 帧头 | 帧体 |
|------|------|
| 4B Length | protobuf api.CallOptions（含 StreamID） |
| 4B Length | Payload |

- **发送侧**：channel.Send(h, payload) 逐段写 4B 头 + 内容，每段独立成帧；StreamID 随 protobuf CallOptions 一起传递，不占帧头。
- **接收侧**：第一次 Recv 得 header 段 Unmarshal 出 api.CallOptions（含 StreamID），据此定位到对应 stream；第二次 Recv 得 payload 段，交给该 stream 的解析器解出请求。
- **CallOptions**：很小（几十字节），payload 可以到 4MB（messageLengthMax），两者编解码互不影响。

## 可观测性

`otel` 包把 grpcx 的 metadata 当作 W3C TraceContext 的载体，两侧接入方式不同：

- **服务端建 span**：`grpcx.NewServer(grpcx.UnaryServerInterceptor(otel.WithUnaryServerInterceptor(tracer, trace.WithSpanKind(trace.SpanKindServer))))`，span 名是 `info.FullMethod`，在 handler 返回或 panic 后结束。
- **服务端限流**：`otel.WithUnaryServerLimInterceptor(tracer, burst)` 在同一位置加一层 `golang.org/x/time/rate` 限流，超限返回 `ResourceExhausted` 且不进入 handler。
- **客户端只注入**：`grpcx.WithUnaryClientInterceptor(otel.WithUnaryClientInterceptor())` 把当前 TraceContext 写进 metadata 后转发，不创建客户端 span；`otel.WithUnaryClientLimInterceptor(burst)` 额外加一层客户端限流。
- **帧级转发**：`otel.WithCallOptions(ctx, propagation.TraceContext{})` 把注入结果做成一枚 `grpcx.CallOption`，直接传给 `RoundTrip`。

`ctx` 上没有 metadata 时提取步骤原样返回 ctx，所以未接入追踪的调用不产生额外开销。

## Performance

Benchmarks run on Intel i5-14600KF (Linux), same-host Docker bridge network. client benchmark container runs unconstrained, server containers each limited to 1 CPU (compose cpus: "1"). -cpu=N sets GOMAXPROCS=N: N parallel workers via b.RunParallel over a single client connection. Speedup > 1.0 means grpcx faster. Every benchmark sends one untimed warmup call first, so the lazy connect of `grpc.NewClient` is not charged to the first measured call; the numbers below were measured against the library at tag `v1.16.22` with `-benchtime=10s -benchmem -count=1`, and only the client process is counted.

### startup
```bash
docker compose up -d --build --wait grpc grpcx
docker compose run --rm bench-grpcx
docker compose run --rm bench-grpc
```

`go test -bench` only reports the client side. To read what the server itself spends, set `GRPCX_STATS_ADDR` (e.g. `":9091"`) on either demo server; it then serves per-process counters at `/stats`: call count and peak in-flight, handler duration percentiles, heap allocation from `runtime/metrics`, container CPU from cgroup, and read/write syscall counters from `/proc/self/io`. Unset, the endpoint does not start and no interceptor is installed.

### Latency & Throughput

| Payload | Concurrency | gRPC ns/op | grpcx ns/op | Speedup | gRPC QPS | grpcx QPS | gRPC allocs/op | grpcx allocs/op |
|---------|-------------|------------|-------------|---------|----------|-----------|----------------|-----------------|
| 1KB | 1 | 89,788 | 54,602 | 1.64x | 11,137 | 18,314 | 83 | 38 |
| 1KB | 2 | 63,715 | 36,559 | 1.74x | 15,695 | 27,353 | 80 | 38 |
| 1KB | 4 | 40,218 | 23,702 | 1.70x | 24,864 | 42,191 | 78 | 38 |
| 1KB | 8 | 29,541 | 20,093 | 1.47x | 33,851 | 49,769 | 77 | 38 |
| 1KB | 16 | 21,480 | 17,813 | 1.21x | 46,555 | 56,139 | 77 | 38 |
| 1KB | 32 | 16,558 | 16,829 | 0.98x | 60,394 | 59,421 | 77 | 38 |
| 1KB | 64 | 14,099 | 16,564 | 0.85x | 70,927 | 60,372 | 77 | 38 |
| 1KB | 128 | 13,601 | 16,309 | 0.83x | 73,524 | 61,316 | 77 | 38 |
| 1KB | 256 | 14,271 | 15,469 | 0.92x | 70,072 | 64,645 | 77 | 38 |
| 5KB | 1 | 95,834 | 62,166 | 1.54x | 10,435 | 16,086 | 83 | 38 |
| 5KB | 2 | 69,540 | 41,255 | 1.69x | 14,380 | 24,239 | 80 | 38 |
| 5KB | 4 | 46,684 | 29,596 | 1.58x | 21,421 | 33,788 | 78 | 38 |
| 5KB | 8 | 36,107 | 25,814 | 1.40x | 27,695 | 38,739 | 78 | 38 |
| 5KB | 16 | 27,943 | 23,283 | 1.20x | 35,787 | 42,950 | 78 | 38 |
| 5KB | 32 | 22,784 | 21,736 | 1.05x | 43,890 | 46,007 | 77 | 38 |
| 5KB | 64 | 21,934 | 21,595 | 1.02x | 45,591 | 46,307 | 77 | 38 |
| 5KB | 128 | 20,983 | 20,378 | 1.03x | 47,658 | 49,073 | 77 | 38 |
| 5KB | 256 | 20,825 | 19,871 | 1.05x | 48,019 | 50,325 | 77 | 38 |
| 1MB | 1 | 1,558,018 | 999,192 | 1.56x | 642 | 1,001 | 104 | 38 |
| 1MB | 2 | 1,683,048 | 698,705 | 2.41x | 594 | 1,431 | 116 | 39 |
| 1MB | 4 | 1,723,481 | 706,546 | 2.44x | 580 | 1,415 | 116 | 39 |
| 1MB | 8 | 1,664,819 | 721,896 | 2.31x | 601 | 1,385 | 109 | 39 |
| 1MB | 16 | 1,592,093 | 740,567 | 2.15x | 628 | 1,350 | 101 | 38 |
| 1MB | 32 | 1,648,284 | 738,344 | 2.23x | 607 | 1,354 | 101 | 38 |
| 1MB | 64 | 1,621,793 | 732,268 | 2.21x | 617 | 1,366 | 98 | 38 |
| 1MB | 128 | 1,594,732 | 754,784 | 2.11x | 627 | 1,325 | 93 | 38 |
| 1MB | 256 | 1,661,512 | 725,102 | 2.29x | 602 | 1,379 | 96 | 38 |

### Summary

- **1KB**: grpcx leads from 1 to 16 workers (1.21x–1.74x). From 32 workers on, the single-CPU server is the ceiling and gRPC comes out slightly ahead (0.83x–0.98x). Peak QPS: grpcx 64,645 at 256 workers, gRPC 73,524 at 128.
- **5KB**: grpcx leads at every concurrency level, 1.02x–1.69x, but from 32 workers on the two are level (grpcx peak 46,307 QPS at 64, gRPC 48,019 at 256).
- **1MB**: grpcx leads at every concurrency level, 1.56x–2.44x, latency 0.70–1.00 ms vs gRPC 1.56–1.72 ms.
- **Memory**: since CodecV2 a call no longer allocates a payload buffer of its own. `stdCodecV2.Marshal` sizes the message with `proto.Size`, takes a frame buffer from the process-wide pool (`mem.GetBuf`) and writes into it with `MarshalAppend`; `Free` hands the buffer back to the pool once the frame is sent. B/op is therefore at most one payload copy instead of two — over the whole matrix above: 1KB 3.4KB vs gRPC 5.9–6.2KB, 5KB 7.7KB vs 10.3–10.7KB, 1MB 1.05–1.07MB vs 1.06–1.19MB. That is about half of gRPC at 1KB, three quarters at 5KB, and level at 1MB, where what is left is the decoded reply. The older "roughly two payloads of buffer per call" reading belongs to the pre-CodecV2 path, where every `proto.Marshal` returned a fresh buffer; registering the byte-slice codec again brings that behaviour back and reproduces 2.17MB at 1MB (same host, loopback instead of the bridge network).

### cleanup
```bash
docker system prune -a -f
```

## 架构设计：与标准 gRPC 分层对应
grpcx 采用「上层语义全兼容 + 底层传输层替换」的架构设计，完整保留 gRPC 经过验证的核心编程模型，仅替换标准化但沉重的 HTTP/2 传输栈，实现内网场景的极致性能。

| 分层 | 标准 gRPC 实现 | grpcx 实现 | 核心说明 |
|------|-------------|------------|---------|
| **业务契约层** | Proto3 标准 IDL + protoc 代码生成<br>生成 `ServiceDesc`、客户端桩与服务端骨架 | 100% 复用 gRPC 生成的 `ServiceDesc` 与业务代码<br>无需重新定义 proto、无需重新生成代码 | 业务层零差异，最大化复用现有 gRPC 生态 |
| **客户端接口层** | `grpc.ClientConnInterface` 标准接口<br>`grpc.Dial()` 丰富配置项 | 完整实现 `grpc.ClientConnInterface` 接口<br>`grpcx.Dial()` 精简核心配置 | 接口完全兼容，业务代码无需修改即可替换 |
| **服务端接口层** | `grpc.Server` + `RegisterService()` 注册服务 | `grpcx.Server` + `RegisterService()` 直接接收 `grpc.ServiceDesc` | 编程模型完全对齐，学习成本极低 |
| **核心RPC调度层** | 基于 HTTP/2 Stream 映射 RPC 调用<br>支持一元 / 客户端流 / 服务端流 / 双向流 | 自研 4 字节长度帧 + protobuf 调用头实现 RPC 调度<br>支持一元调用与客户端流；服务端流、双向流返回 `Unimplemented` | 一元调用语义一致，仅底层流载体不同 |
| **扩展拦截器层** | 标准一元 / 流式拦截器接口<br>丰富的第三方拦截器生态 | 独立实现拦截器体系<br>服务端一元拦截器，客户端一元拦截器（流式拦截器仅为接口占位）<br>连接级 `transport.Handler` 由 `grpcx.Server` 内嵌，对外暴露单连接的 `Handle` | 设计思想一致，无法直接复用 gRPC 第三方拦截器 |
| **服务治理层** | 可插拔 Resolver / Balancer<br>支持 etcd / Consul 等多种服务发现<br>丰富的负载均衡策略 | 内置 DNS 服务发现 + 连接池与健康检查<br>DNS 结果只用于连接池定容，Pod 间分摊交给 K8s | gRPC 面向通用场景能力更全；grpcx 保留 K8s 内网核心能力 |
| **元数据上下文层** | `grpc/metadata` 基于 HTTP/2 Header 传递 | `grpcx/metadata` 基于协议帧内嵌传递 | 业务使用方式完全一致，仅底层承载载体不同 |
| **序列化层** | 默认 Protobuf 序列化，支持自定义 Codec | `grpcx/encoding` 模块，默认 Protobuf 序列化 | 序列化协议完全一致，复用 protoc 生成代码 |
| **传输协议层** | HTTP/2 + gRPC 帧协议<br>标准公开协议，包含完整流控、拥塞控制能力 | 4 字节长度帧 + protobuf 调用头（transport 源自 containerd ttrpc）<br>仅保留核心帧封装与 StreamID 复用 | **最核心差异层**，也是 1.50–2.50 倍性能优势的来源 |
| **可观测性层** | OpenTelemetry 插件式扩展<br>链路追踪、指标、日志生态完善 | 内置 `otel` 包：服务端 span + W3C TraceContext 经 `metadata.MD` 传播 + 可选限流<br>客户端拦截器只注入上下文，不创建 span | 追踪可开箱接入；指标与日志仍需业务侧自行埋点 |
| **网络IO层** | 基于 Go 标准库 `net/http2`<br>底层 TCP 传输 | 基于 Go 原生 `net.Conn`<br>底层 TCP 传输 | 均基于 TCP 传输，grpcx 绕过 HTTP/2 栈直接操作裸连接 |

> 设计本质：grpcx 不是 gRPC 的分支或魔改版本，而是一套完整独立的 RPC 实现。它保留了 gRPC 成熟的核心语义与编程模型，只替换了为通用性而设计的重型传输层，从而在 K8s 内网场景下获得极致的性能表现。

## 安装

```bash
go get github.com/vimcoders/grpcx
```

## 快速开始
```go
// 服务端
server := grpcx.NewServer()
server.RegisterService(&api.EchoService_ServiceDesc, &EchoHandler{})
server.ListenAndServe(context.Background(), ":50051")

// 客户端
conn, _ := grpcx.Dial("EchoService:50051")
client := api.NewEchoServiceClient(conn)
resp, _ := client.Echo(context.Background(), &api.EchoRequest{Message: "hello"})
```

## 适用场景

- K8s 内网微服务通信
- 对延迟敏感的场景
- 同主机/局域网部署

## 不适用场景

- 跨公网通信（需要 TLS、丰富重试策略）
- 需要复杂负载均衡（如一致性哈希）
- 与标准 gRPC 服务端互通（协议不同）
