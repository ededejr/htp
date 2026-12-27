package probe

import "testing"

func TestPrivateIP(t *testing.T) {
	const addr = "fdaa:1:2:3:4:5:6:7"
	if ip, err := PrivateIP(addr); err != nil || ip.String() != addr {
		t.Fatalf("valid private IP: %v, %v", ip, err)
	}
	for _, s := range []string{"", "::", "::1", "0.0.0.0", "127.0.0.1", "10.0.0.1", "::ffff:127.0.0.1", "2001:db8::1", "fd00::1", "fdaa::1%en0", "example.org"} {
		if _, err := PrivateIP(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}
