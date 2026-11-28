package cli

import (
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// proxyFunc returns the proxy for hub requests: proxyURL when set (saved by
// hubctl login, doc 11 §2.5), else HTTPS_PROXY / NO_PROXY as Go reads them,
// else ALL_PROXY, which Go itself ignores. socks5:// URLs work in all three.
func proxyFunc(proxyURL string, getenv func(string) string) (func(*http.Request) (*url.URL, error), error) {
	if proxyURL != "" {
		u, err := parseProxyURL(proxyURL)
		if err != nil {
			return nil, err
		}
		return http.ProxyURL(u), nil
	}
	return func(r *http.Request) (*url.URL, error) {
		if u, err := http.ProxyFromEnvironment(r); u != nil || err != nil {
			return u, err
		}
		all := firstEnv(getenv, "ALL_PROXY", "all_proxy")
		if all == "" || noProxy(r.URL.Hostname(), firstEnv(getenv, "NO_PROXY", "no_proxy")) {
			return nil, nil
		}
		return parseProxyURL(all)
	}, nil
}

// parseProxyURL accepts socks5://, socks5h://, http:// and https:// proxies.
func parseProxyURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid proxy URL %q: want e.g. socks5://127.0.0.1:1080", s)
	}
	switch u.Scheme {
	case "socks5", "socks5h", "http", "https":
		return u, nil
	}
	return nil, fmt.Errorf("invalid proxy URL %q: the scheme must be socks5, socks5h, http or https", s)
}

func firstEnv(getenv func(string) string, names ...string) string {
	for _, n := range names {
		if v := getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// noProxy reports whether host is excluded from ALL_PROXY: by NO_PROXY ("*",
// a host name, ".domain" or "domain" for its subdomains, or a CIDR), and,
// as in Go's own proxy rules, for localhost and loopback addresses.
func noProxy(host, list string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" || isLoopback(host) {
		return true
	}
	for _, e := range strings.Split(list, ",") {
		e = strings.ToLower(strings.TrimSpace(e))
		switch {
		case e == "":
			continue
		case e == "*":
			return true
		case matchCIDR(host, e):
			return true
		}
		if h, _, ok := strings.Cut(e, ":"); ok && !strings.Contains(h, "/") && strings.Count(e, ":") == 1 {
			e = h // drop a port
		}
		e = strings.TrimPrefix(e, ".")
		if host == e || strings.HasSuffix(host, "."+e) {
			return true
		}
	}
	return false
}

func isLoopback(host string) bool {
	a, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && a.IsLoopback()
}

func matchCIDR(host, cidr string) bool {
	p, err := netip.ParsePrefix(cidr)
	if err != nil {
		return false
	}
	a, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && p.Contains(a.Unmap())
}
