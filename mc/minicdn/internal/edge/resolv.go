package edge

import (
	"bufio"
	"bytes"
	"log/slog"
	"net"
	"os"
	"strings"
)

// fallbackResolvers are used when /etc/resolv.conf names no usable server.
var fallbackResolvers = []string{"1.1.1.1", "8.8.8.8"}

// systemResolvers returns the container's DNS servers in nginx resolver
// syntax, so origins resolve the same way they would for any other process
// in the container.
func systemResolvers(log *slog.Logger) []string {
	data, err := os.ReadFile("/etc/resolv.conf")
	if err == nil {
		if r := parseResolvConf(data); len(r) > 0 {
			return r
		}
	}
	log.Warn("no nameserver in /etc/resolv.conf, using public resolvers", "resolvers", fallbackResolvers)
	return fallbackResolvers
}

// parseResolvConf returns the nameserver addresses of a resolv.conf file.
// IPv6 addresses are bracketed as nginx requires; link-local addresses with
// a zone ("fe80::1%eth0") are skipped because nginx cannot use them.
func parseResolvConf(data []byte) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		ip := net.ParseIP(fields[1])
		switch {
		case ip == nil:
			continue
		case ip.To4() != nil:
			out = append(out, ip.String())
		default:
			out = append(out, "["+ip.String()+"]")
		}
	}
	return out
}
