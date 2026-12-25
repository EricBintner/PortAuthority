package discovery

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/EricBintner/PortAuthority/internal/model"
)

func TestReconcileGroupingAndDriftAlerts(t *testing.T) {
	cfg := model.DefaultConfig()
	leases := []model.ProjectLease{
		{
			ID:           "checkout:aaa111",
			Name:         "checkout",
			RepoRoot:     "/code/checkout",
			WorktreePath: "/code/checkout",
			Branch:       "main",
			LeaseType:    model.LeaseTypePrimary,
			RangeStart:   4100,
			RangeEnd:     4109,
			RangeSize:    10,
			Slots: []model.PortSlot{
				{Name: "web", Offset: 0, Port: 4100},
				{Name: "api", Offset: 1, Port: 4101},
			},
			LastActiveAt: "2026-12-24T00:00:00Z",
		},
		{
			ID:            "checkout:aaa111:stripe-bbbb",
			Name:          "checkout",
			RepoRoot:      "/code/checkout",
			WorktreePath:  "/code/checkout-stripe",
			Branch:        "feat/stripe",
			LeaseType:     model.LeaseTypeWorktree,
			ParentLeaseID: "checkout:aaa111",
			RangeStart:    4110,
			RangeEnd:      4119,
			RangeSize:     10,
			Slots: []model.PortSlot{
				{Name: "web", Offset: 0, Port: 4110},
			},
			LastActiveAt: "2026-12-24T00:00:00Z",
		},
		{
			ID:           "billing:ccc222",
			Name:         "billing",
			RepoRoot:     "/code/billing",
			WorktreePath: "/code/billing",
			Branch:       "main",
			LeaseType:    model.LeaseTypePrimary,
			RangeStart:   4120,
			RangeEnd:     4129,
			RangeSize:    10,
			Slots: []model.PortSlot{
				{Name: "web", Offset: 0, Port: 4120},
			},
			LastActiveAt: "2026-12-20T00:00:00Z",
		},
	}

	listeners := []model.LiveListener{
		// Daemon itself -> must be ignored.
		{Port: 4040, PID: 100, Command: "pa"},
		// macOS noise -> must be ignored.
		{Port: 5000, PID: 101, Command: "ControlCenter"},
		// checkout web live on leased 4100.
		{Port: 4100, PID: 200, Command: "node", Framework: "next-server", CWD: "/code/checkout", InferredProjectPath: "/code/checkout", InferredProjectName: "checkout"},
		// checkout drifted onto :3001 (while :3000 is occupied by marketing).
		{Port: 3001, PID: 201, Command: "node", Framework: "vite", CWD: "/code/checkout", InferredProjectPath: "/code/checkout", InferredProjectName: "checkout"},
		// unleased marketing on contested :3000.
		{Port: 3000, PID: 300, Command: "node", Framework: "vite", CWD: "/code/marketing", InferredProjectPath: "/code/marketing", InferredProjectName: "marketing"},
		// billing squatting checkout's api port 4101.
		{Port: 4101, PID: 400, Command: "python3", Framework: "uvicorn", CWD: "/code/billing", InferredProjectPath: "/code/billing", InferredProjectName: "billing"},
		// linked worktree live on 4110.
		{Port: 4110, PID: 500, Command: "node", Framework: "next-server", CWD: "/code/checkout-stripe", InferredProjectPath: "/code/checkout-stripe", InferredProjectName: "checkout"},
	}

	res := Reconcile(leases, listeners, nil, cfg, false, 100)

	if len(res.ActiveProjects) != 1 {
		t.Fatalf("expected 1 active top-level project (checkout with child worktree), got %d", len(res.ActiveProjects))
	}
	if len(res.ActiveProjects[0].Children) != 1 || res.ActiveProjects[0].Children[0].Live != 1 {
		t.Fatalf("expected nested live worktree child, got %+v", res.ActiveProjects[0].Children)
	}
	if len(res.IdleProjects) != 1 || res.IdleProjects[0].Lease.ID != "billing:ccc222" {
		t.Fatalf("expected billing idle, got %+v", res.IdleProjects)
	}
	if res.Unmanaged == nil || len(res.Unmanaged) != 0 {
		t.Fatalf("expected empty non-nil Unmanaged slice, got %#v", res.Unmanaged)
	}

	// Conflicts contains ONLY CROSS_PROJECT_SQUAT and SPLIT_BIND_CONFLICT.
	if len(res.Conflicts) != 1 || res.Conflicts[0].Kind != model.DriftCrossProjectSquat {
		t.Fatalf("expected only cross-project squat in Conflicts, got %+v", res.Conflicts)
	}

	seenKinds := map[model.DriftAlertKind]bool{}
	for _, a := range res.Alerts {
		seenKinds[a.Kind] = true
	}
	for _, want := range []model.DriftAlertKind{
		model.DriftPortDrift,
		model.DriftContestedDefault,
		model.DriftCrossProjectSquat,
		model.DriftAutoIncrementSuspected,
	} {
		if !seenKinds[want] {
			t.Errorf("expected drift alert kind %s, got alerts: %+v", want, res.Alerts)
		}
	}

	// Verify drifted slot on checkout carries quiet DriftNote.
	foundDriftNote := false
	for _, sv := range res.ActiveProjects[0].Slots {
		if sv.Port == 3001 && sv.DriftNote == "drifted from :3000" {
			foundDriftNote = true
		}
	}
	if !foundDriftNote {
		t.Fatalf("expected drifted slot :3001 with DriftNote on checkout, got %+v", res.ActiveProjects[0].Slots)
	}
}

func TestReconcileObservedGitProjectsAndWorktrees(t *testing.T) {
	root := t.TempDir()
	primary := filepath.Join(root, "demo-app")
	wt := filepath.Join(root, "demo-app-feat")
	wtGitDir := filepath.Join(primary, ".git", "worktrees", "demo-app-feat")
	mustMkdirAll(t, wtGitDir)
	mustWriteFile(t, filepath.Join(primary, ".git", "HEAD"), "ref: refs/heads/main\n")
	mustWriteFile(t, filepath.Join(wtGitDir, "commondir"), "../..\n")
	mustWriteFile(t, filepath.Join(wtGitDir, "HEAD"), "ref: refs/heads/feat/search\n")
	mustMkdirAll(t, wt)
	mustWriteFile(t, filepath.Join(wt, ".git"), "gitdir: "+wtGitDir+"\n")

	cfg := model.DefaultConfig()
	listeners := []model.LiveListener{
		// Unleased primary repo with Vite on :5174 (suspected auto-increment from :5173) + second Vite + uvicorn + unknown.
		{Port: 5174, PID: 1001, Command: "node", Framework: "vite", CWD: primary},
		{Port: 5175, PID: 1002, Command: "node", Framework: "vite", CWD: primary},
		{Port: 8001, PID: 1003, Command: "python3", Framework: "uvicorn", CWD: primary},
		{Port: 5432, PID: 1004, Command: "postgres", Framework: "postgres", CWD: primary},
		{Port: 6379, PID: 1005, Command: "redis-server", Framework: "redis", CWD: primary},
		{Port: 7777, PID: 1006, Command: "custom", Framework: "custom", CWD: primary},
		// Unleased linked worktree with Vite on :5176.
		{Port: 5176, PID: 2001, Command: "node", Framework: "vite", CWD: wt},
	}

	res := Reconcile(nil, listeners, nil, cfg, false, 9999)

	if len(res.Conflicts) != 0 {
		t.Fatalf("expected 0 conflicts, got %+v", res.Conflicts)
	}
	if len(res.Unmanaged) != 0 {
		t.Fatalf("expected 0 unmanaged groups, got %+v", res.Unmanaged)
	}
	if len(res.ActiveProjects) != 1 {
		t.Fatalf("expected 1 observed top-level project, got %d: %+v", len(res.ActiveProjects), res.ActiveProjects)
	}
	pg := res.ActiveProjects[0]
	if pg.Origin != model.LeaseOriginObserved || pg.Lease.Origin != model.LeaseOriginObserved {
		t.Fatalf("expected observed origin, got %q / %q", pg.Origin, pg.Lease.Origin)
	}
	if pg.Lease.RangeStart != 0 || pg.Lease.RangeEnd != 0 {
		t.Fatalf("expected RangeStart/End 0 for observed project, got %d-%d", pg.Lease.RangeStart, pg.Lease.RangeEnd)
	}
	if len(pg.Children) != 1 || pg.Children[0].Origin != model.LeaseOriginObserved {
		t.Fatalf("expected 1 observed nested worktree child, got %+v", pg.Children)
	}

	slotByPort := map[int]model.SlotView{}
	for _, sv := range pg.Slots {
		slotByPort[sv.Port] = sv
	}
	if slotByPort[5174].Name != "web" || slotByPort[5174].DriftNote != "drifted from :5173" {
		t.Fatalf("unexpected slot 5174: %+v", slotByPort[5174])
	}
	if slotByPort[5175].Name != "web-2" {
		t.Fatalf("expected disambiguated web-2 for 5175, got %+v", slotByPort[5175])
	}
	if slotByPort[8001].Name != "api" {
		t.Fatalf("expected api for 8001, got %+v", slotByPort[8001])
	}
	if slotByPort[5432].Name != "db" {
		t.Fatalf("expected db for 5432, got %+v", slotByPort[5432])
	}
	if slotByPort[6379].Name != "cache" {
		t.Fatalf("expected cache for 6379, got %+v", slotByPort[6379])
	}
	if slotByPort[7777].Name != "port-7777" {
		t.Fatalf("expected port-7777 for 7777, got %+v", slotByPort[7777])
	}
}

func TestReconcileServicesAndOtherBuckets(t *testing.T) {
	cfg := model.DefaultConfig()
	listeners := []model.LiveListener{
		{Port: 11434, PID: 10, Command: "ollama", CWD: "/"},
		{Port: 1234, PID: 11, Command: "LM Studio", CWD: "/"},
		{Port: 6379, PID: 12, Command: "redis-server", CWD: "/"},
		{Port: 6380, PID: 13, Command: "valkey-server", CWD: "/"},
		{Port: 5432, PID: 14, Command: "postgres", CWD: "/"},
		{Port: 3306, PID: 15, Command: "mysqld", CWD: "/"},
		{Port: 3307, PID: 16, Command: "mariadbd", CWD: "/"},
		{Port: 27017, PID: 17, Command: "mongod", CWD: "/"},
		{Port: 2375, PID: 18, Command: "com.docker.backend", CWD: "/"},
		{Port: 32222, PID: 19, Command: "OrbStack", CWD: "/"},
		{Port: 8081, PID: 20, Command: "caddy", CWD: "/"},
		{Port: 8082, PID: 21, Command: "nginx", CWD: "/"},
		{Port: 9001, PID: 22, Command: "minio", CWD: "/"},
		{Port: 3457, PID: 23, Command: "node", Args: "/opt/claude-code-router/index.js", CWD: "/"},
		// Unrelated non-repo non-service listener -> OtherListeners.
		{Port: 19999, PID: 24, Command: "mystery-daemon", CWD: "/"},
	}

	res := Reconcile(nil, listeners, nil, cfg, false, 9999)

	if len(res.Conflicts) != 0 {
		t.Fatalf("expected 0 conflicts for services, got %+v", res.Conflicts)
	}
	if len(res.Unmanaged) != 0 {
		t.Fatalf("expected 0 unmanaged for services, got %+v", res.Unmanaged)
	}
	if len(res.OtherListeners) != 1 || res.OtherListeners[0].Port != 19999 {
		t.Fatalf("expected only port 19999 in OtherListeners, got %+v", res.OtherListeners)
	}
	if len(res.Services) != 14 {
		t.Fatalf("expected 14 service groups, got %d: %+v", len(res.Services), res.Services)
	}
}

func TestReconcileSplitBindConflict(t *testing.T) {
	cfg := model.DefaultConfig()
	listeners := []model.LiveListener{
		// Split bind conflict: two distinct PIDs on :3000 with conflicting bind addresses.
		{Port: 3000, PID: 100, BindAddress: "127.0.0.1", BindAddresses: []string{"127.0.0.1"}, Command: "node"},
		{Port: 3000, PID: 101, BindAddress: "::1", BindAddresses: []string{"::1"}, Command: "node"},
		// Normal single-PID dual-stack on :4100 -> NOT a conflict.
		{Port: 4100, PID: 200, BindAddress: "127.0.0.1", BindAddresses: []string{"127.0.0.1", "::1"}, Command: "node"},
		// Uvicorn + reloader child sharing exact same address on :8000 -> NOT a conflict.
		{Port: 8000, PID: 300, BindAddress: "127.0.0.1", BindAddresses: []string{"127.0.0.1"}, Command: "uvicorn"},
		{Port: 8000, PID: 301, BindAddress: "127.0.0.1", BindAddresses: []string{"127.0.0.1"}, Command: "uvicorn"},
		// Split bind conflict: 127.0.0.1 vs * on :5173.
		{Port: 5173, PID: 400, BindAddress: "127.0.0.1", BindAddresses: []string{"127.0.0.1"}, Command: "node"},
		{Port: 5173, PID: 401, BindAddress: "*", BindAddresses: []string{"*"}, Command: "node"},
	}

	res := Reconcile(nil, listeners, nil, cfg, false, 9999)

	if len(res.Listeners) != len(listeners) {
		t.Fatalf("expected all %d listeners preserved, got %d", len(listeners), len(res.Listeners))
	}
	if len(res.Conflicts) != 2 {
		t.Fatalf("expected exactly 2 split-bind conflicts, got %+v", res.Conflicts)
	}
	for _, c := range res.Conflicts {
		if c.Kind != model.DriftSplitBindConflict || c.Severity != "error" {
			t.Fatalf("unexpected conflict entry: %+v", c)
		}
	}
	if res.Conflicts[0].Port != 3000 || res.Conflicts[1].Port != 5173 {
		t.Fatalf("expected conflicts on 3000 and 5173, got %+v", res.Conflicts)
	}
}

func TestReconcileSamePortMultiPIDDedup(t *testing.T) {
	root := t.TempDir()
	obsRepo := filepath.Join(root, "api-app")
	mustMkdirAll(t, filepath.Join(obsRepo, ".git"))
	mustWriteFile(t, filepath.Join(obsRepo, ".git", "HEAD"), "ref: refs/heads/main\n")

	leasedRepo := filepath.Join(root, "leased-app")
	mustMkdirAll(t, filepath.Join(leasedRepo, ".git"))
	mustWriteFile(t, filepath.Join(leasedRepo, ".git", "HEAD"), "ref: refs/heads/main\n")

	cfg := model.DefaultConfig()
	leases := []model.ProjectLease{
		{
			ID:           "leased-app:abc123",
			Name:         "leased-app",
			RepoRoot:     leasedRepo,
			WorktreePath: leasedRepo,
			Branch:       "main",
			LeaseType:    model.LeaseTypePrimary,
			RangeStart:   4100,
			RangeEnd:     4109,
			RangeSize:    10,
			Slots:        []model.PortSlot{{Name: "web", Offset: 0, Port: 4100}},
		},
	}

	listeners := []model.LiveListener{
		// Observed project: uvicorn parent (PID 200) and python3.12 child (PID 100) sharing :8090.
		{Port: 8090, PID: 100, Command: "python3.12", Framework: "python3.12", CWD: obsRepo},
		{Port: 8090, PID: 200, Command: "python3.12", Framework: "uvicorn", CWD: obsRepo},
		// Observed project: two generic listeners on :9090; prefer specific framework over cmd==fw.
		{Port: 9090, PID: 150, Command: "node", Framework: "node", CWD: obsRepo},
		{Port: 9090, PID: 250, Command: "node", Framework: "webpack", CWD: obsRepo},
		// Observed project: two identical listeners on :9091; prefer smaller PID.
		{Port: 9091, PID: 350, Command: "custom", Framework: "custom", CWD: obsRepo},
		{Port: 9091, PID: 310, Command: "custom", Framework: "custom", CWD: obsRepo},
		// Drifted leased project: generic node (PID 400) and vite (PID 500) sharing :3001 (auto-increment from :3000).
		{Port: 3001, PID: 400, Command: "node", Framework: "node", CWD: leasedRepo, InferredProjectPath: leasedRepo, InferredProjectName: "leased-app"},
		{Port: 3001, PID: 500, Command: "node", Framework: "vite", CWD: leasedRepo, InferredProjectPath: leasedRepo, InferredProjectName: "leased-app"},
	}

	res := Reconcile(leases, listeners, nil, cfg, false, 9999)

	// Verify observed dedup.
	var obsGroup *model.ProjectGroup
	var leasedGroup *model.ProjectGroup
	for i := range res.ActiveProjects {
		switch res.ActiveProjects[i].Lease.Name {
		case "api-app":
			obsGroup = &res.ActiveProjects[i]
		case "leased-app":
			leasedGroup = &res.ActiveProjects[i]
		}
	}
	if obsGroup == nil {
		t.Fatalf("expected observed api-app group, got %+v", res.ActiveProjects)
	}
	if len(obsGroup.Slots) != 3 {
		t.Fatalf("expected 3 deduplicated observed slots (8090, 9090, 9091), got %d: %+v", len(obsGroup.Slots), obsGroup.Slots)
	}
	obsByPort := map[int]model.SlotView{}
	for _, s := range obsGroup.Slots {
		obsByPort[s.Port] = s
	}
	if obsByPort[8090].Name != "api" || obsByPort[8090].Listener == nil || obsByPort[8090].Listener.PID != 200 {
		t.Fatalf("expected uvicorn PID 200 as 'api' on :8090, got %+v", obsByPort[8090])
	}
	if obsByPort[9090].Listener == nil || obsByPort[9090].Listener.PID != 250 {
		t.Fatalf("expected specific framework webpack PID 250 on :9090, got %+v", obsByPort[9090])
	}
	if obsByPort[9091].Listener == nil || obsByPort[9091].Listener.PID != 310 {
		t.Fatalf("expected smaller PID 310 on :9091, got %+v", obsByPort[9091])
	}

	// Verify drifted dedup on leased project and DriftNote preservation.
	if leasedGroup == nil {
		t.Fatalf("expected leased-app active group, got %+v", res.ActiveProjects)
	}
	var drifted3001 []model.SlotView
	for _, s := range leasedGroup.Slots {
		if s.Port == 3001 {
			drifted3001 = append(drifted3001, s)
		}
	}
	if len(drifted3001) != 1 {
		t.Fatalf("expected 1 deduplicated drifted slot for :3001, got %+v", drifted3001)
	}
	if drifted3001[0].Listener == nil || drifted3001[0].Listener.PID != 500 || drifted3001[0].DriftNote != "drifted from :3000" {
		t.Fatalf("expected vite PID 500 with drift note preserved, got %+v", drifted3001[0])
	}
}

func TestReconcileSplitBindTailscaleAndDisjointNoConflict(t *testing.T) {
	cfg := model.DefaultConfig()
	cfg.IgnoredProcesses = append(cfg.IgnoredProcesses, "IPNExtension")

	listeners := []model.LiveListener{
		// Ignored Tailscale IPNExtension on wildcard/tailnet vs non-ignored app on 127.0.0.1 -> NO conflict.
		{Port: 3000, PID: 100, BindAddress: "*", BindAddresses: []string{"*"}, Command: "IPNExtension"},
		{Port: 3000, PID: 101, BindAddress: "127.0.0.1", BindAddresses: []string{"127.0.0.1"}, Command: "node"},
		// Disjoint non-ignored tailnet IPv4+IPv6 vs loopback -> NO conflict.
		{Port: 8080, PID: 200, BindAddress: "100.74.58.17", BindAddresses: []string{"100.74.58.17", "fd7a:115c:a1e0::1"}, Command: "tailscaled"},
		{Port: 8080, PID: 201, BindAddress: "127.0.0.1", BindAddresses: []string{"127.0.0.1"}, Command: "node"},
		// Non-ignored loopback split 127.0.0.1 vs ::1 -> TRUE conflict.
		{Port: 5173, PID: 300, BindAddress: "127.0.0.1", BindAddresses: []string{"127.0.0.1"}, Command: "node"},
		{Port: 5173, PID: 301, BindAddress: "::1", BindAddresses: []string{"::1"}, Command: "node"},
		// Overlapping specific address with differing signatures -> TRUE conflict.
		{Port: 9000, PID: 400, BindAddress: "100.74.58.17", BindAddresses: []string{"100.74.58.17"}, Command: "app-a"},
		{Port: 9000, PID: 401, BindAddress: "100.74.58.17", BindAddresses: []string{"100.74.58.17", "fd7a:115c:a1e0::1"}, Command: "app-b"},
		// Non-ignored fe80::1%lo0 vs localhost -> TRUE conflict (both loopback).
		{Port: 4200, PID: 500, BindAddress: "fe80::1%lo0", BindAddresses: []string{"fe80::1%lo0"}, Command: "node"},
		{Port: 4200, PID: 501, BindAddress: "localhost", BindAddresses: []string{"localhost"}, Command: "node"},
	}

	res := Reconcile(nil, listeners, nil, cfg, false, 9999)
	if len(res.Conflicts) != 3 {
		t.Fatalf("expected exactly 3 split-bind conflicts (4200, 5173, 9000), got %d: %+v", len(res.Conflicts), res.Conflicts)
	}
	gotPorts := []int{res.Conflicts[0].Port, res.Conflicts[1].Port, res.Conflicts[2].Port}
	wantPorts := []int{4200, 5173, 9000}
	for i := range wantPorts {
		if gotPorts[i] != wantPorts[i] {
			t.Fatalf("conflict ports = %v, want %v", gotPorts, wantPorts)
		}
	}
}

func TestMonorepoSlotNamingAndInferFramework(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "websites")
	marketingDir := filepath.Join(repo, "apps", "marketing")
	docsDir := filepath.Join(repo, "apps", "docs")
	marketingSiteSrc := filepath.Join(repo, "apps", "marketing-site", "src")
	siteAppDir := filepath.Join(repo, "apps", "site", "app")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustWriteFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	mustMkdirAll(t, marketingDir)
	mustMkdirAll(t, docsDir)
	mustMkdirAll(t, marketingSiteSrc)
	mustMkdirAll(t, siteAppDir)

	cfg := model.DefaultConfig()
	listeners := []model.LiveListener{
		{Port: 3000, PID: 100, Command: "node", Args: "vite dev", CWD: marketingDir},
		{Port: 3001, PID: 101, Command: "node", Args: "vite dev", CWD: docsDir},
		{Port: 3002, PID: 102, Command: "node", Args: "next dev", CWD: marketingSiteSrc},
		{Port: 3003, PID: 103, Command: "node", Args: "astro dev", CWD: siteAppDir},
		{Port: 6006, PID: 104, Command: "node", Args: "storybook dev -p 6006 --vite", CWD: repo},
		{Port: 8000, PID: 105, Command: "python3", Args: "python3 -m prep.cli serve --port 8000", CWD: repo},
	}

	res := Reconcile(nil, listeners, nil, cfg, false, 9999)
	if len(res.ActiveProjects) != 1 {
		t.Fatalf("expected 1 active observed monorepo project, got %d: %+v", len(res.ActiveProjects), res.ActiveProjects)
	}
	slotByPort := map[int]string{}
	for _, sv := range res.ActiveProjects[0].Slots {
		slotByPort[sv.Port] = sv.Name
	}
	want := map[int]string{
		3000: "marketing",
		3001: "docs",
		3002: "marketing-site",
		3003: "site",
		6006: "storybook",
		8000: "api",
	}
	for port, wantName := range want {
		if got := slotByPort[port]; got != wantName {
			t.Errorf("port %d slot name = %q, want %q (all: %+v)", port, got, wantName, slotByPort)
		}
	}

	fwCases := []struct {
		cmd, args string
		wantFW    string
		wantSlot  string
	}{
		{"node", "storybook dev --vite", "storybook", "storybook"},
		{"node", "docusaurus start", "docs", "docs"},
		{"python3", "mkdocs serve", "docs", "docs"},
		{"node", "mintlify dev", "docs", "docs"},
		{"node", "vitepress dev docs", "docs", "docs"},
		{"node", "wrangler dev", "wrangler", "worker"},
		{"workerd", "serve", "wrangler", "worker"},
		{"node", "miniflare dist/index.js", "wrangler", "worker"},
		{"node", "prisma studio", "prisma-studio", "studio"},
		{"python3.12", "python3.12 -m prep.cli serve", "python-api", "api"},
		{"python", "python app/api.py", "python-api", "api"},
		{"python3", "python3 -m http.server 8080", "python-http", "web"},
		{"python3", "uvicorn app:app", "uvicorn", "api"},
	}
	for _, tc := range fwCases {
		gotFW := InferFramework(tc.cmd, tc.args)
		if gotFW != tc.wantFW {
			t.Errorf("InferFramework(%q, %q) = %q, want %q", tc.cmd, tc.args, gotFW, tc.wantFW)
		}
		if gotSlot := SlotNameForFramework(gotFW, 9999); gotSlot != tc.wantSlot {
			t.Errorf("SlotNameForFramework(%q, 9999) = %q, want %q", gotFW, gotSlot, tc.wantSlot)
		}
	}
}

func TestServiceFilteringDedupAndExpandedRules(t *testing.T) {
	cfg := model.DefaultConfig()
	listeners := []model.LiveListener{
		// LM Studio: primary :1234 + internal helper :41343 -> keep ONLY :1234.
		{Port: 1234, PID: 20, Command: "LM Studio", CWD: "/"},
		{Port: 41343, PID: 21, Command: "LM Studio", CWD: "/"},
		// Ollama: primary :11434 + duplicate PID on :11434 + high helper :49885 -> keep ONLY lower PID on :11434.
		{Port: 11434, PID: 35, Command: "ollama", CWD: "/"},
		{Port: 11434, PID: 30, Command: "ollama", CWD: "/"},
		{Port: 49885, PID: 36, Command: "ollama", CWD: "/"},
		// llama.cpp: ONLY high port :54156 -> MUST keep it!
		{Port: 54156, PID: 40, Command: "llama-server", CWD: "/"},
		// Expanded serviceRules.
		{Port: 8085, PID: 41, Command: "python3", Args: "-m mlx_lm.server", CWD: "/"},
		{Port: 8005, PID: 42, Command: "python3", Args: "-m vllm.entrypoints.openai.api_server", CWD: "/"},
		{Port: 4001, PID: 43, Command: "python3", Args: "litellm --config config.yaml", CWD: "/"},
		{Port: 6333, PID: 44, Command: "qdrant", CWD: "/"},
		{Port: 7700, PID: 45, Command: "meilisearch", CWD: "/"},
		{Port: 4222, PID: 46, Command: "nats-server", CWD: "/"},
		{Port: 5672, PID: 47, Command: "rabbitmq-server", CWD: "/"},
		{Port: 8025, PID: 48, Command: "mailpit", CWD: "/"},
		{Port: 8026, PID: 49, Command: "mailhog", CWD: "/"},
	}

	res := Reconcile(nil, listeners, nil, cfg, false, 9999)
	if len(res.OtherListeners) != 0 {
		t.Fatalf("expected 0 OtherListeners, got %+v", res.OtherListeners)
	}
	svcByKey := map[string]model.ServiceGroup{}
	for _, sg := range res.Services {
		svcByKey[sg.Key] = sg
	}
	for _, key := range []string{
		"lm-studio", "ollama", "llama-cpp", "mlx-lm", "vllm", "litellm",
		"qdrant", "meilisearch", "nats", "rabbitmq", "mailpit", "mailhog",
	} {
		if _, ok := svcByKey[key]; !ok {
			t.Errorf("missing expected service group %q (got keys: %+v)", key, svcByKey)
		}
	}

	lm := svcByKey["lm-studio"]
	if len(lm.Listeners) != 1 || lm.Listeners[0].Port != 1234 {
		t.Fatalf("expected LM Studio filtered to [:1234], got %+v", lm.Listeners)
	}
	ol := svcByKey["ollama"]
	if len(ol.Listeners) != 1 || ol.Listeners[0].Port != 11434 || ol.Listeners[0].PID != 30 {
		t.Fatalf("expected Ollama deduped & filtered to [:11434 PID 30], got %+v", ol.Listeners)
	}
	ll := svcByKey["llama-cpp"]
	if len(ll.Listeners) != 1 || ll.Listeners[0].Port != 54156 {
		t.Fatalf("expected llama.cpp high port :54156 preserved, got %+v", ll.Listeners)
	}
}

func TestAnnotateProjectPathContainerAndSystem(t *testing.T) {
	cases := []string{
		"",
		"/",
		"/Users/dev/Library/Containers/io.tailscale.ipn.macos/Data",
		"/Users/dev/Library/Group Containers/group.com.example/Data",
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cases = append(cases, home)
	}
	for _, cwd := range cases {
		p, n := AnnotateProjectPath(cwd)
		if p != "" || n != "" {
			t.Errorf("AnnotateProjectPath(%q) = (%q, %q), want (\"\", \"\")", cwd, p, n)
		}
	}
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
