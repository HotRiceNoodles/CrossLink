package middleware

import (
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"

	"github.com/gin-gonic/gin"
)

// proxiedUntrusted latches once a request has arrived through a reverse proxy
// that ClientIP() does not trust: the peer is a loopback or private address
// carrying a parseable forwarding header, yet the resolved client is still
// that peer. Behind the compose ingress (caddy / nginx) with
// server.trusted_proxies unset that is every external request, and every
// ClientIP()-keyed feature — login and auth-failure limiting, IP rate limits,
// audit records — collapses into the proxy's single address. The readiness
// check (admin.checkTrustedProxies) reports it from here.
var proxiedUntrusted atomic.Bool

// ObserveProxyTrust must be mounted after the engine's trusted proxies are
// set: it reads ClientIP(), whose verdict depends on them. Two header lookups
// per request until it latches, nothing after.
func ObserveProxyTrust() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !proxiedUntrusted.Load() && arrivesViaUntrustedProxy(c) {
			if proxiedUntrusted.CompareAndSwap(false, true) {
				slog.Warn("requests arrive through a reverse proxy whose X-Forwarded-For is ignored: server.trusted_proxies does not include it, so every client shares its address (one login/auth-failure bucket, one IP rate-limit bucket, audit records naming the proxy)",
					"peer", c.RemoteIP())
			}
		}
		c.Next()
	}
}

// ProxiedUntrustedSeen reports whether ObserveProxyTrust has latched.
func ProxiedUntrustedSeen() bool { return proxiedUntrusted.Load() }

// trustedProxyCIDRs mirrors the engine's trusted proxies for callers that need
// the verdict on the DIRECT peer of a connection — ClientIP() answers a
// different question (who the client is) and Gin exposes no other way to ask.
// Set from the list the engine accepted, by the code that configures it.
var trustedProxyCIDRs atomic.Pointer[[]*net.IPNet]

// SetTrustedProxies records the proxies the engine trusts, in the forms
// gin.Engine.SetTrustedProxies takes (an IP address, or a CIDR). An empty or
// nil list empties the set; an entry that is neither leaves it untouched.
func SetTrustedProxies(list []string) error {
	if len(list) == 0 {
		trustedProxyCIDRs.Store(nil)
		return nil
	}
	cidrs := make([]*net.IPNet, 0, len(list))
	for _, entry := range list {
		if !strings.Contains(entry, "/") {
			ip := net.ParseIP(entry)
			if ip == nil {
				return fmt.Errorf("trusted proxy %q is not an IP address or CIDR", entry)
			}
			if v4 := ip.To4(); v4 != nil {
				ip = v4
			}
			cidrs = append(cidrs, &net.IPNet{IP: ip, Mask: net.CIDRMask(len(ip)*8, len(ip)*8)})
			continue
		}
		_, cidr, err := net.ParseCIDR(entry)
		if err != nil {
			return fmt.Errorf("trusted proxy %q: %w", entry, err)
		}
		cidrs = append(cidrs, cidr)
	}
	trustedProxyCIDRs.Store(&cidrs)
	return nil
}

// IsTrustedProxy reports whether ip is a reverse proxy the engine trusts.
func IsTrustedProxy(ip net.IP) bool {
	if ip == nil {
		return false
	}
	cidrs := trustedProxyCIDRs.Load()
	if cidrs == nil {
		return false
	}
	for _, cidr := range *cidrs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// CookieSecure reports whether a cookie set on this response may carry the
// Secure flag. It follows the scheme the BROWSER spoke rather than a constant:
// browsers refuse Secure cookies on plain-HTTP origins other than localhost,
// and the admin console survives a page reload only through its httpOnly
// session cookie — a constant Secure flag logs an HTTP deployment out on every
// reload. The scheme is TLS on the connection itself, or, when the direct peer
// is a trusted reverse proxy, the one it forwarded. X-Forwarded-Proto from
// anyone else is client input and decides nothing.
func CookieSecure(c *gin.Context) bool {
	if c.Request.TLS != nil {
		return true
	}
	if !IsTrustedProxy(net.ParseIP(c.RemoteIP())) {
		return false
	}
	proto, _, _ := strings.Cut(c.GetHeader("X-Forwarded-Proto"), ",")
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

func arrivesViaUntrustedProxy(c *gin.Context) bool {
	remote := net.ParseIP(c.RemoteIP())
	// Only a same-host or container-network proxy is recognisable: a public
	// peer sending X-Forwarded-For is as likely a client spoofing it.
	if remote == nil || (!remote.IsLoopback() && !remote.IsPrivate()) {
		return false
	}
	if !forwardingHeaderValid(c) {
		return false
	}
	client := net.ParseIP(c.ClientIP())
	return client != nil && client.Equal(remote)
}

// forwardingHeaderValid requires X-Forwarded-For to be a list of IPs, or
// X-Real-IP a single one — what a proxy writes. A client's stray header is
// junk and must not pass for a proxy.
func forwardingHeaderValid(c *gin.Context) bool {
	if xff := c.Request.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		valid := true
		for _, part := range strings.Split(strings.Join(xff, ","), ",") {
			if net.ParseIP(strings.TrimSpace(part)) == nil {
				valid = false
				break
			}
		}
		if valid {
			return true
		}
	}
	return net.ParseIP(strings.TrimSpace(c.GetHeader("X-Real-IP"))) != nil
}
