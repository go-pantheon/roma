package client

import (
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// ValidAccountURL permits cleartext only on an explicit loopback address.
func ValidAccountURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || raw != u.Scheme+"://"+u.Host {
		return false
	}
	host, port := u.Hostname(), u.Port()
	switch {
	case port != "":
		if !validPort(port) || u.Host != net.JoinHostPort(host, port) {
			return false
		}
	case strings.Contains(host, ":"):
		if u.Host != "["+host+"]" {
			return false
		}
	case u.Host != host:
		return false
	}
	if u.Scheme == "http" {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Zone() == "" && !ip.Is4In6() && ip.IsLoopback()
	}
	return u.Scheme == "https" && validHost(host)
}

func ValidGateTCP(raw string) bool {
	host, port, err := net.SplitHostPort(raw)
	return err == nil && net.JoinHostPort(host, port) == raw && validHost(host) && validPort(port)
}

func validPort(port string) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n > 0 && port[0] != '0'
}

var hostLabel = regexp.MustCompile("^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$")

func validHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == "" && !ip.Is4In6() && !ip.IsUnspecified()
	}
	if len(host) > 253 {
		return false
	}
	var last string
	for label := range strings.SplitSeq(host, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
		last = label
	}
	return strings.Trim(last, "0123456789") != ""
}
