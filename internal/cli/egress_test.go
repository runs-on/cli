package cli

import (
	"strings"
	"testing"
)

func TestEgressValidation(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"http://proxy:1", true}, {"https://proxy.internal:65535", true},
		{"http://[2001:db8::2]:8080", true}, {"https://10.0.0.1:443", true},
		{"", false}, {"http://host", false}, {"http://:80", false}, {"http://host:0", false},
		{"http://host:65536", false}, {"http://host:abc", false}, {"ftp://host:21", false},
		{"http://user@proxy:8080", false}, {"http://a:b@proxy:8080", false},
		{"http://proxy:80/", false}, {"http://proxy:80?", false}, {"http://proxy:80#", false},
		{"http://a b:80", false}, {"http://proxy:80\n", false},
		{"http://" + strings.Repeat("abc.", 62) + "a:80", false},
	} {
		e := egressConfig{Proxy: &tc.value}
		if err := e.check("ec2", false); (err == nil) != tc.valid {
			t.Errorf("proxy %q: valid=%t, error=%v", tc.value, tc.valid, err)
		}
	}
	e := egressConfig{Proxy: new("https://proxy:443"), NoProxy: []string{"host", ".test", "127.0.0.1", "::1", "10.0.0.0/8", "2001:db8::/32"}}
	if err := e.check("ec2", false); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{"", "*", "bad host", "a,b", "a:80", "..test", "10.0.0.0/33", "::1/129", "https://host", "host\nX=1", strings.Repeat("abc.", 64) + "a"} {
		e.NoProxy = []string{entry}
		if e.check("ec2", false) == nil {
			t.Errorf("accepted no_proxy entry %q", entry)
		}
	}
	for _, ids := range [][]string{{}, {"sg-0123456G"}, {"sg-123456789"}, {"sg-ABCDEF00"}, {"sg-00000000", "sg-00000000"}, {"sg-00000001", "sg-00000002", "sg-00000003", "sg-00000004", "sg-00000005", "sg-00000006"}} {
		if (egressConfig{SecurityGroups: ids}).check("ec2", false) == nil {
			t.Error("accepted invalid security_groups")
		}
	}
	for _, e := range []egressConfig{{SecurityGroups: []string{"sg-0123456789abcdef0", "sg-01234567"}}, {Proxy: new("http://proxy:8080")}} {
		if e.checkFlex(nil) != nil || e.checkFlex([]string{"*"}) == nil || e.check("lambda", false) == nil || e.check("byoc/pool", false) == nil {
			t.Error("wrong backend decision")
		}
		if (e.check("ec2", true) != nil) != (e.Proxy != nil) {
			t.Error("wrong Windows decision")
		}
	}
}
