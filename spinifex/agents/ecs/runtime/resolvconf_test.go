package runtime

import (
	"os"
	"path/filepath"
	"testing"
)

func writeConf(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// A task namespace cannot reach the systemd-resolved stub on 127.0.0.53, so an
// awsvpc container gets the stub's upstream list; any other case keeps the host file.
func TestResolvConfSource(t *testing.T) {
	dir := t.TempDir()
	stub := writeConf(t, dir, "stub", "# stub\nnameserver 127.0.0.53\noptions edns0 trust-ad\nsearch .\n")
	direct := writeConf(t, dir, "direct", "nameserver 10.71.0.2\n")
	mixed := writeConf(t, dir, "mixed", "nameserver 127.0.0.53\nnameserver 10.71.0.2\n")
	empty := writeConf(t, dir, "empty", "search .\n")
	upstream := writeConf(t, dir, "upstream", "nameserver 10.71.0.2\n")
	missing := filepath.Join(dir, "missing")

	cases := []struct {
		name, netns, host, upstream, want string
	}{
		{"host network keeps stub", "", stub, upstream, stub},
		{"stub with upstream", "/run/netns/t", stub, upstream, upstream},
		{"stub without upstream", "/run/netns/t", stub, missing, stub},
		{"direct resolver", "/run/netns/t", direct, upstream, direct},
		{"stub and direct", "/run/netns/t", mixed, upstream, mixed},
		{"no nameserver", "/run/netns/t", empty, upstream, empty},
		{"no host file", "/run/netns/t", missing, upstream, missing},
	}
	for _, c := range cases {
		if got := resolvConfSource(c.netns, c.host, c.upstream); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}
