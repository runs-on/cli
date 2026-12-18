package cli

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Keep in step with the controller (cmd/runs-ond/egress.go).
type egressConfig struct {
	SecurityGroups []string `yaml:"security_groups,omitempty"`
	Proxy          *string  `yaml:"proxy,omitempty"`
	NoProxy        []string `yaml:"no_proxy,omitempty"`
}

var groupID = regexp.MustCompile(`^sg-[0-9a-f]{8}([0-9a-f]{9})?$`)
var hostLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func dnsHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// Only an authority, never credentials or URL suffixes: this is an instance tag.
func proxyURL(raw string) bool {
	scheme, authority, ok := strings.Cut(raw, "://")
	if !ok || (scheme != "http" && scheme != "https") {
		return false
	}
	host, port, err := net.SplitHostPort(authority)
	if err != nil {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return false
	}
	if strings.HasPrefix(authority, "[") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	return dnsHost(host)
}

func (e egressConfig) check(backend string, windows bool) error {
	if e.SecurityGroups != nil && (len(e.SecurityGroups) == 0 || len(e.SecurityGroups) > 5) {
		return errors.New("egress.security_groups: give 1 to 5 group IDs")
	}
	for i, id := range e.SecurityGroups {
		if !groupID.MatchString(id) {
			return errors.New("egress.security_groups: each ID must be sg- followed by 8 or 17 lowercase hex digits")
		}
		if slices.Contains(e.SecurityGroups[:i], id) {
			return fmt.Errorf("egress.security_groups: duplicate %s", id)
		}
	}
	if e.NoProxy != nil && e.Proxy == nil {
		return errors.New("egress.no_proxy requires egress.proxy")
	}
	if e.Proxy == nil && len(e.SecurityGroups) == 0 {
		return nil
	}
	switch {
	case backend == "lambda":
		return errors.New("egress.security_groups and egress.proxy require EC2: Lambda MicroVMs run outside the VPC")
	case backend == "byoc" || strings.HasPrefix(backend, "byoc/"):
		return errors.New("egress.security_groups and egress.proxy are not supported on BYOC host guests or their EC2 overflow")
	case e.Proxy == nil:
		return nil
	case windows:
		return errors.New("egress.proxy is not supported on Windows runners")
	case len(*e.Proxy) > 256:
		return errors.New("egress.proxy: at most 256 characters in the instance tag")
	case !proxyURL(*e.Proxy):
		return errors.New("egress.proxy: use http://host:port or https://host:port without credentials, path, query or fragment")
	case len(strings.Join(e.NoProxy, ",")) > 256:
		return errors.New("egress.no_proxy: at most 256 characters including commas in the instance tag")
	}
	for _, entry := range e.NoProxy {
		if ip, err := netip.ParseAddr(entry); err == nil && ip.Zone() == "" {
			continue
		}
		if _, err := netip.ParsePrefix(entry); err == nil {
			continue
		}
		if !dnsHost(strings.TrimPrefix(entry, ".")) {
			return errors.New("egress.no_proxy: give hosts, .domains, IP addresses or CIDRs")
		}
	}
	return nil
}

func (e egressConfig) checkFlex(lambda []string) error {
	if len(lambda) != 0 && (e.SecurityGroups != nil || e.Proxy != nil) {
		return errors.New("egress.security_groups and egress.proxy require EC2: remove allow.lambda")
	}
	return e.check("ec2", false)
}
