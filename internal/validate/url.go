package validate

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

var (
	blockedCIDRs []*net.IPNet
	aliasRe      = regexp.MustCompile(`^[0-9a-zA-Z_-]{3,12}$`)
)

func init() {
	privateCIDRs := []string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"127.0.0.0/8",
		"169.254.0.0/16",
		"::1/128",
		"fc00::/7",
	}
	for _, cidr := range privateCIDRs {
		_, network, err := net.ParseCIDR(cidr)
		if err == nil {
			blockedCIDRs = append(blockedCIDRs, network)
		}
	}
}

func URL(raw string) (string, error) {
	if len(raw) > 2048 {
		return "", fmt.Errorf("url exceeds maximum length of 2048 characters")
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid url: %w", err)
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("only http and https urls are allowed")
	}

	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("url must have a host")
	}

	if err := checkSSRF(host); err != nil {
		return "", err
	}

	normalized := normalize(u)
	return normalized, nil
}

func Alias(alias string) error {
	if !aliasRe.MatchString(alias) {
		return fmt.Errorf("custom alias must be 3-12 alphanumeric, hyphen, or underscore characters")
	}
	return nil
}

func normalize(u *url.URL) string {
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""

	if u.RawQuery != "" {
		params, _ := url.ParseQuery(u.RawQuery)
		keys := make([]string, 0, len(params))
		for k := range params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		sorted := url.Values{}
		for _, k := range keys {
			sorted[k] = params[k]
		}
		u.RawQuery = sorted.Encode()
	}

	return u.String()
}

func checkSSRF(host string) error {
	addrs, err := net.LookupHost(host)
	if err != nil {
		return fmt.Errorf("cannot resolve host %q: %w", host, err)
	}

	for _, addr := range addrs {
		ip := net.ParseIP(addr)
		if ip == nil {
			continue
		}
		for _, network := range blockedCIDRs {
			if network.Contains(ip) {
				return fmt.Errorf("url resolves to a private or reserved address")
			}
		}
	}
	return nil
}
