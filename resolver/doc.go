// Package resolver turns an endpoint into the addresses it currently resolves
// to.
//
// DNS is the only scheme implemented: Resolve looks the host up with the process
// DNS configuration and pairs every result with the port the target carries. An
// empty host, or a host that resolves to nothing, is an error rather than an
// empty list, so a caller never builds an empty connection pool by accident. The
// DNS resolver holds no resources, so Close is a no-op.
package resolver
