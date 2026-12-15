package relay

import (
	"net"
	"strconv"
	"strings"
)

// parseHostHeader validates an HTTP/1.1 Host header and returns its normalized lower-case host
// (without port, IPv6 brackets, or a single DNS trailing dot). Malformed hosts, invalid ports,
// control characters, and userinfo/path delimiters are rejected so DNS rebinding or host-header
// smuggling cannot bypass the allowlist.
func parseHostHeader(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c <= 0x20 || c >= 0x7f || c == '/' || c == '\\' || c == '?' || c == '#' || c == '@' {
			return "", false
		}
	}

	var host string
	if strings.HasPrefix(raw, "[") {
		end := strings.IndexByte(raw, ']')
		if end < 0 {
			return "", false
		}
		inner := raw[1:end]
		rest := raw[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") || !validTCPPort(rest[1:]) {
				return "", false
			}
		}
		ip := net.ParseIP(inner)
		if ip == nil || !strings.Contains(inner, ":") {
			return "", false
		}
		return strings.ToLower(inner), true
	}

	switch strings.Count(raw, ":") {
	case 0:
		host = raw
	case 1:
		h, port, _ := strings.Cut(raw, ":")
		if !validTCPPort(port) {
			return "", false
		}
		host = h
	default:
		return "", false
	}

	if host == "" {
		return "", false
	}
	if strings.HasSuffix(host, ".") {
		host = strings.TrimSuffix(host, ".")
		// Reject empty, double trailing dot, or IPv4 literal with trailing dot (e.g. "127.0.0.1.").
		if host == "" || strings.HasSuffix(host, ".") || net.ParseIP(host) != nil {
			return "", false
		}
	}
	return strings.ToLower(host), true
}

func validTCPPort(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

// isAllowedLoopbackHost reports whether raw is a loopback Host header accepted by the desktop
// loopback relay (127.0.0.1:8091). Guards against browser DNS rebinding from Chromium on the desktop.
func isAllowedLoopbackHost(raw string) bool {
	h, ok := parseHostHeader(raw)
	return ok && isLoopbackHost(h)
}

// isAllowedMQTTRelayHost reports whether raw is an expected Service DNS name or loopback Host
// header for the read-only apps MQTT stream relay (teknoirbot-mqtt-relay.teknoir-desktop:8092).
func isAllowedMQTTRelayHost(raw string) bool {
	h, ok := parseHostHeader(raw)
	if !ok {
		return false
	}
	if isLoopbackHost(h) {
		return true
	}
	switch h {
	case "teknoirbot-mqtt-relay",
		"teknoirbot-mqtt-relay.teknoir-desktop",
		"teknoirbot-mqtt-relay.teknoir-desktop.svc",
		"teknoirbot-mqtt-relay.teknoir-desktop.svc.cluster.local":
		return true
	default:
		return false
	}
}
