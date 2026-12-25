//go:build darwin

package discovery

import "testing"

func TestParseLsofListenOutputDeduplicates(t *testing.T) {
	sample := `p48122
cnode
u501
tIPv4
n127.0.0.1:4100
tIPv6
n[::1]:4100
p48123
cpython3.12
n*:4101 (LISTEN)
`
	got := ParseLsofListenOutput(sample)
	if len(got) != 2 {
		t.Fatalf("expected 2 deduplicated listeners, got %d: %+v", len(got), got)
	}
	if got[0].Port != 4100 || got[0].PID != 48122 || len(got[0].BindAddresses) != 2 {
		t.Fatalf("unexpected first listener: %+v", got[0])
	}
	if got[1].Port != 4101 || got[1].Command != "python3.12" || got[1].BindAddress != "*" {
		t.Fatalf("unexpected second listener: %+v", got[1])
	}
}

func TestParseLsofCWDAndPS(t *testing.T) {
	cwds := ParseLsofCWDOutput("p10\nfCWD\nn/Users/dev/app\np20\nn/Users/dev/api\n")
	if cwds[10] != "/Users/dev/app" || cwds[20] != "/Users/dev/api" {
		t.Fatalf("unexpected cwds: %+v", cwds)
	}
	ps := ParsePSOutput("  10   10 node /Users/dev/app/node_modules/.bin/vite --port 4100\n  20   20 uvicorn main:app\n")
	if ps[10].pgid != 10 || ps[20].pgid != 20 {
		t.Fatalf("unexpected ps output: %+v", ps)
	}
	if InferFramework("node", ps[10].args) != "vite" {
		t.Fatalf("expected vite framework")
	}
}
