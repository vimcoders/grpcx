// Package balancer picks the connection a call travels over.
//
// DialContext resolves an endpoint through the DNS resolver, dials one transport
// per resolved address, and returns a round robin Picker over them. A keepalive
// loop pings each backend once per keepalive period, drops the ones that fail,
// and dials replacements so the pool matches the resolved address count.
//
// Pod-level load balancing is left to the K8s Service in front of the pods: Pick
// never looks at the method, so every backend is equally eligible. Round robin
// over DNS-resolved connections is the only strategy implemented; Builder
// exists so another one can be built on the same Picker contract.
package balancer
