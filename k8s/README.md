# Ubuntu Server 24.04.3 LTS 搭建 3 节点 K8s 集群（v1.35.4）

## 1. 前置环境配置
```bash
swapoff -a && sed -i '/swap/s/^/#/' /etc/fstab
modprobe overlay && modprobe br_netfilter
echo 'br_netfilter' | sudo tee /etc/modules-load.d/br_netfilter.conf
cat > /etc/sysctl.d/k8s.conf <<EOF
net.bridge.bridge-nf-call-iptables  = 1
net.bridge.bridge-nf-call-ip6tables = 1
net.ipv4.ip_forward                 = 1
EOF
sysctl --system
```
### 2. 添加阿里云 Kubernetes 密钥
```bash
curl -fsSL https://mirrors.aliyun.com/kubernetes-new/core/stable/v1.35/deb/Release.key | \
gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg
# 3. 添加阿里云 Kubernetes 源（国内！）
echo "deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://mirrors.aliyun.com/kubernetes-new/core/stable/v1.35/deb/ /" | \
tee /etc/apt/sources.list.d/kubernetes.list
apt update
apt install kubeadm kubectl kubelet
```
### 3. 安装containerd
```bash
apt install -y apt-transport-https ca-certificates curl gnupg
curl -fsSL http://mirrors.aliyun.com/docker-ce/linux/ubuntu/gpg | gpg --dearmor -o /etc/apt/keyrings/docker.gpg
echo \
  "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] http://mirrors.aliyun.com/docker-ce/linux/ubuntu \
  $(lsb_release -cs) stable" | tee /etc/apt/sources.list.d/docker.list > /dev/null
apt update
apt install containerd.io
mkdir -p /etc/containerd
containerd config default > /etc/containerd/config.toml
sed -i "s|sandbox = 'registry.k8s.io/pause:.*'|sandbox = 'registry.aliyuncs.com/google_containers/pause:3.10.1'|" /etc/containerd/config.toml
systemctl daemon-reload
systemctl restart containerd
systemctl restart kubelet
```

### 4. 初始化集群
```bash
kubeadm init \
  --image-repository=registry.aliyuncs.com/google_containers \
  --kubernetes-version=v1.35.4 \
  --pod-network-cidr=10.244.0.0/16

```
### 5. 网络插件
```bash
kubectl create -f https://raw.githubusercontent.com/projectcalico/calico/v3.32.0/manifests/v1_crd_projectcalico_org.yaml
kubectl create -f https://raw.githubusercontent.com/projectcalico/calico/v3.32.0/manifests/tigera-operator.yaml
kubectl create -f https://raw.githubusercontent.com/projectcalico/calico/v3.32.0/manifests/custom-resources.yaml
sed -i 's|192.168.0.0/16|10.244.0.0/16|g' custom-resources.yaml
kubectl patch installation.operator.tigera.io default --type merge -p '{"spec":{"calicoNetwork":{"linuxDataplane":"BPF", "bpfNetworkBootstrap":"Enabled", "kubeProxyManagement":"Enabled"}}}'
kubectl delete pod -n tigera-operator -l name=tigera-operator
kubectl delete pod -n calico-system -l k8s-app=calico-node
```
### 6. 加入节点
```bash
sudo hostnamectl set-hostname k8s-node1
kubeadm join 192.168.1.24:6443 --token 7zolz4.9hf9yw9e0bvchg29 \
        --discovery-token-ca-cert-hash sha256:667161b159ff2a462d1e6c58fc154e9b7276ea5dca87d7ebe293a714f651098d
```
### 7. 安装看板
```bash
mkdir -p $HOME/.kube
sudo cp -i /etc/kubernetes/admin.conf $HOME/.kube/config
sudo chown $(id -u):$(id -g) $HOME/.kube/config
kubectl apply -f https://raw.githubusercontent.com/kubernetes-sigs/headlamp/main/kubernetes-headlamp.yaml
kubectl create serviceaccount admin -n kube-system
kubectl create clusterrolebinding admin-binding --clusterrole=cluster-admin --serviceaccount=kube-system:admin
kubectl create token admin -n kube-system
kubectl port-forward -n kube-system service/headlamp 8080:80 --address 0.0.0.0
nohup kubectl port-forward -n kube-system service/headlamp 8080:80 --address 0.0.0.0 > /dev/null 2>&1 &
```
### 8. 安装指标采集
```bash
wget https://github.com/kubernetes-sigs/metrics-server/releases/latest/download/components.yaml
# 2. 添加 --kubelet-insecure-tls 参数
sed -i '/--metric-resolution=15s/a\        - --kubelet-insecure-tls' components.yaml
kubectl top pod -n loki -sum
```
### 9.loki
```bash
helm repo list
NAME                    URL
grafana                 https://grafana.github.io/helm-charts
grafana-community       https://grafana-community.github.io/helm-charts

# 重新部署
helm upgrade --install loki oci://ghcr.io/grafana-community/helm-charts/loki \
  -n loki \
  -f loki-values.yaml

helm upgrade --install loki oci://ghcr.io/grafana-community/helm-charts/loki \
  -n loki \
  -f loki-mono.yaml

helm upgrade --install alloy grafana/alloy   --namespace loki   -f alloy-values.yaml

# 用 grafana-community 的独立 grafana chart
helm upgrade --install grafana oci://ghcr.io/grafana-community/helm-charts/grafana \
  -n loki \
  --set service.type=NodePort \
  --set adminPassword=admin

helm install openebs openebs/openebs \
  --namespace openebs \
  --create-namespace \
  --set engines.replicated.mayastor.enabled=false \
  --set engines.local.lvm.enabled=false \
  --set engines.local.zfs.enabled=false \
  --set monitoring.enabled=false \
  --set loki.enabled=false \
  --set minio.enabled=false \
  --set alloy.enabled=false
 # 1860+24682
helm upgrade --install prometheus oci://ghcr.io/prometheus-community/charts/prometheus -f prometheus.yaml -n loki --create-namespace

Add data source http://prometheus-server

Add data source http://loki-gateway
```

### 镜像加速
```bash
# 1. 创建目录
mkdir -p /etc/containerd/certs.d/{docker.io,registry.k8s.io,ghcr.io,gcr.io,quay.io}

# 2. docker.io
cat > /etc/containerd/certs.d/docker.io/hosts.toml <<'TOML'
[host."https://docker.m.daocloud.io"]
capabilities = ["pull","resolve"]
TOML

# 3. registry.k8s.io
cat > /etc/containerd/certs.d/registry.k8s.io/hosts.toml <<'TOML'
[host."https://k8s.m.daocloud.io"]
capabilities = ["pull","resolve"]
TOML

# 4. ghcr.io
cat > /etc/containerd/certs.d/ghcr.io/hosts.toml <<'TOML'
[host."https://ghcr.m.daocloud.io"]
capabilities = ["pull","resolve"]
TOML

# 5. gcr.io
cat > /etc/containerd/certs.d/gcr.io/hosts.toml <<'TOML'
[host."https://gcr.m.daocloud.io"]
capabilities = ["pull","resolve"]
TOML

# 6. quay.io
cat > /etc/containerd/certs.d/quay.io/hosts.toml <<'TOML'
[host."https://quay.m.daocloud.io"]
capabilities = ["pull","resolve"]
TOML

# 权限+重启
systemctl daemon-reload
systemctl restart containerd
```