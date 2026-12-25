package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/EricBintner/PortAuthority/internal/api"
	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/client"
	"github.com/EricBintner/PortAuthority/internal/discovery"
	"github.com/EricBintner/PortAuthority/internal/guard"
	"github.com/EricBintner/PortAuthority/internal/identity"
	"github.com/EricBintner/PortAuthority/internal/installer"
	"github.com/EricBintner/PortAuthority/internal/mcp"
	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/procstart"
	"github.com/EricBintner/PortAuthority/internal/runner"
	"github.com/EricBintner/PortAuthority/internal/store"
)

type exitCodeError struct {
	code int
}

func (e exitCodeError) Error() string {
	return fmt.Sprintf("exit status %d", e.code)
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(0)
	}

	sub := os.Args[1]
	args := os.Args[2:]
	ctx := context.Background()

	var err error
	switch sub {
	case "daemon":
		err = cmdDaemon(args)
	case "claim":
		err = cmdClaim(ctx, args)
	case "status":
		err = cmdStatus(ctx, args)
	case "inspect":
		err = cmdInspect(ctx, args)
	case "stop":
		err = cmdStop(ctx, args)
	case "release":
		err = cmdRelease(ctx, args)
	case "run":
		err = cmdRun(ctx, args)
	case "export":
		err = cmdExport(ctx, args)
	case "mcp":
		err = cmdMCP(ctx)
	case "guard":
		err = cmdGuard(ctx, args)
	case "install":
		err = cmdInstall(args)
	case "uninstall":
		err = cmdUninstall(args)
	case "open":
		err = cmdOpen(ctx, args)
	case "setup":
		err = cmdSetup(args)
	case "version", "--version", "-v":
		fmt.Printf("port-authority %s\n", broker.Version)
	case "help", "--help", "-h":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", sub)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		var codeErr exitCodeError
		if errors.As(err, &codeErr) {
			os.Exit(codeErr.code)
		}
		fmt.Fprintf(os.Stderr, "port-authority %s: %v\n", sub, err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`Port Authority (pa) — Localhost Port Lease Manager & LLM Handshake Broker

Usage:
  port-authority daemon [--web] [--host 127.0.0.1] [--port 4040] [--data-dir <dir>] [--allow-remote]
  port-authority claim [path] [--services web,api] [--range-size 10] [--worktree] [--write-contracts] [--json]
  port-authority status [--json] [--show-system]
  port-authority inspect <port> [--json]
  port-authority stop [path-or-id] [--slot <name>] [--signal SIGTERM|SIGKILL] [--json]
  port-authority release [path-or-id] [--force] [--json]
  port-authority run [--slot web] [--cwd <dir>] -- <command...>
  port-authority open [--print-url] [--no-open]
  port-authority install claude [--dry-run] [--allow-dev-path] [--binary <path>]
  port-authority uninstall claude
  port-authority export
  port-authority mcp
  port-authority guard check [--cwd <dir>] [--cmd "<command>"] [--agent <name>] [--json]
  port-authority guard session-start [--cwd <dir>] [--agent <name>]
  port-authority setup [claude|cursor|antigravity|all]
  port-authority version
`)
}

func generateTokenHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func writeTokenFile(dir, token string) error {
	tokenPath := filepath.Join(dir, "dashboard.token")
	tmpPath := tokenPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, tokenPath)
}

func defaultAgentsStatus() []model.AgentInstallStatus {
	st, err := installer.ClaudeStatus(installer.DefaultClaudeOptions())
	if err != nil {
		return []model.AgentInstallStatus{}
	}
	return []model.AgentInstallStatus{{
		Agent:           st.Agent,
		Installed:       st.Installed,
		MCPConfigured:   st.MCPConfigured,
		HooksConfigured: st.HooksConfigured,
		BinaryPath:      st.BinaryPath,
		Details:         st.Details,
	}}
}

func shouldStartTCPAtBoot(goos string, webFlag, portFlagPassed bool, envWeb, envPort string) bool {
	if goos == "windows" {
		return true
	}
	return webFlag || portFlagPassed || envWeb == "1" || envPort != ""
}

func cmdDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	defaultHost := envOr("PA_DAEMON_HOST", "127.0.0.1")
	defaultPort := envIntOr("PA_DAEMON_PORT", 4040)

	host := fs.String("host", defaultHost, "loopback host to bind")
	port := fs.Int("port", defaultPort, "port to bind")
	enableWeb := fs.Bool("web", false, "enable local HTTP web dashboard listener at startup")
	dataDir := fs.String("data-dir", "", "override persistent data directory")
	allowRemote := fs.Bool("allow-remote", false, "allow binding to a non-loopback host")
	if err := fs.Parse(permuteArgs(fs, args)); err != nil {
		return err
	}
	if !*allowRemote && !isLoopbackHost(*host) {
		return fmt.Errorf("refusing to bind non-loopback host %q (pass --allow-remote to override)", *host)
	}
	portPassed := flagPassed(fs, "port")
	startTCP := shouldStartTCPAtBoot(runtime.GOOS, *enableWeb, portPassed, os.Getenv("PA_DAEMON_WEB"), os.Getenv("PA_DAEMON_PORT"))

	dir := *dataDir
	if dir == "" {
		var err error
		dir, err = store.DefaultDataDir()
		if err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil && !errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("chmod data dir: %w", err)
	}

	lockFile, err := acquireDaemonLock(dir)
	if err != nil {
		return err
	}
	defer releaseDaemonLock(lockFile)

	token, err := generateTokenHex(32)
	if err != nil {
		return fmt.Errorf("generate dashboard token: %w", err)
	}
	if err := writeTokenFile(dir, token); err != nil {
		return fmt.Errorf("write dashboard token: %w", err)
	}

	dbPath := filepath.Join(dir, "registry.db")
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	// Sync configured daemon host/port when TCP listener is explicitly started at boot.
	if startTCP {
		if cfg, err := st.GetConfig(); err == nil && (cfg.DaemonHost != *host || cfg.DaemonPort != *port) {
			cfg.DaemonHost = *host
			cfg.DaemonPort = *port
			_ = st.SaveConfig(cfg)
		}
	}

	b := broker.New(st, nil)
	b.PurgeStaleRuns()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	b.StartReconciler(ctx)

	var (
		webMu      sync.Mutex
		tcpSrv     *http.Server
		activeAddr string
		apiSrv     *api.Server
		handler    http.Handler
	)

	enableWebListener := func(allowEphemeralFallback bool) (string, string, error) {
		webMu.Lock()
		defer webMu.Unlock()
		if tcpSrv != nil && activeAddr != "" {
			return fmt.Sprintf("http://%s/?token=%s", activeAddr, token), activeAddr, nil
		}

		ln, lerr := net.Listen("tcp", fmt.Sprintf("%s:%d", *host, *port))
		if lerr != nil && allowEphemeralFallback {
			ln, lerr = net.Listen("tcp", fmt.Sprintf("%s:0", *host))
		}
		if lerr != nil {
			return "", "", lerr
		}
		addr := ln.Addr().String()
		apiSrv.SetDaemonOrigin("http://" + addr)

		srv := &http.Server{
			Addr:              addr,
			Handler:           handler,
			ReadHeaderTimeout: 5 * time.Second,
		}
		tcpSrv = srv
		activeAddr = addr

		go func() {
			if serr := srv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
				fmt.Fprintf(os.Stderr, "Port Authority web listener error: %v\n", serr)
			}
		}()
		return fmt.Sprintf("http://%s/?token=%s", addr, token), addr, nil
	}

	apiSrv = api.NewServerWithOptions(b, api.ServerOptions{
		DashboardToken: token,
		ShutdownFn:     stop,
		EnableWebFn: func(_ context.Context) (string, string, error) {
			return enableWebListener(true)
		},
		AgentsStatusFn: defaultAgentsStatus,
	})
	handler = apiSrv.Handler()

	errCh := make(chan error, 2)

	var unixSrv *http.Server
	var unixLn net.Listener
	sockPath := filepath.Join(dir, "daemon.sock")
	if runtime.GOOS != "windows" {
		unixLn, err = listenUnixSocket(sockPath)
		if err != nil {
			return err
		}
		defer func() {
			_ = os.Remove(sockPath)
		}()
		unixSrv = &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 5 * time.Second,
			ConnContext: func(connCtx context.Context, _ net.Conn) context.Context {
				return api.WithTrustedConn(connCtx, true)
			},
		}
		go func() {
			errCh <- unixSrv.Serve(unixLn)
		}()
	}

	startedAddr := ""
	if startTCP {
		explicitPort := portPassed || os.Getenv("PA_DAEMON_PORT") != ""
		_, startedAddr, err = enableWebListener(!explicitPort)
		if err != nil {
			if unixSrv != nil {
				shCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = unixSrv.Shutdown(shCtx)
				cancel()
			}
			return err
		}
	}

	switch {
	case unixLn != nil && startedAddr != "":
		fmt.Fprintf(os.Stderr, "Port Authority daemon v%s listening on unix:%s and http://%s (db: %s)\n", broker.Version, sockPath, startedAddr, dbPath)
	case unixLn != nil:
		fmt.Fprintf(os.Stderr, "Port Authority daemon v%s listening on unix:%s (db: %s)\n", broker.Version, sockPath, dbPath)
	default:
		fmt.Fprintf(os.Stderr, "Port Authority daemon v%s listening on http://%s (db: %s)\n", broker.Version, startedAddr, dbPath)
	}

	shutdownAll := func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		webMu.Lock()
		srv := tcpSrv
		webMu.Unlock()
		if srv != nil {
			_ = srv.Shutdown(shCtx)
		}
		if unixSrv != nil {
			_ = unixSrv.Shutdown(shCtx)
		}
	}

	select {
	case <-ctx.Done():
		shutdownAll()
		return nil
	case err := <-errCh:
		shutdownAll()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func cmdClaim(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("claim", flag.ContinueOnError)
	servicesFlag := fs.String("services", "web,api", "comma-separated service slot names")
	rangeSize := fs.Int("range-size", 0, "block size for new lease (default: 10)")
	worktree := fs.Bool("worktree", false, "force sibling worktree lease")
	writeContracts := fs.Bool("write-contracts", false, "write .port-authority.json and .env.ports")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(permuteArgs(fs, args)); err != nil {
		return err
	}

	projPath := ""
	if fs.NArg() > 0 {
		projPath = fs.Arg(0)
	} else {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		projPath = wd
	}

	var services []string
	for _, s := range strings.Split(*servicesFlag, ",") {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			services = append(services, trimmed)
		}
	}

	req := model.ClaimRequest{
		ProjectPath: projPath,
		Services:    services,
		RangeSize:   *rangeSize,
		Actor:       "cli",
	}
	if flagPassed(fs, "worktree") {
		wt := *worktree
		req.Worktree = &wt
	}
	if flagPassed(fs, "write-contracts") {
		wc := *writeContracts
		req.WriteContracts = &wc
	}

	c := client.New("")
	if err := c.EnsureDaemon(ctx); err != nil {
		return err
	}
	resp, err := c.Claim(ctx, req)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(resp)
	}
	fmt.Println(resp.Terms)
	if len(resp.ContractFilesWritten) > 0 {
		fmt.Printf("Contract files written: %s\n", strings.Join(resp.ContractFilesWritten, ", "))
	}
	return nil
}

func cmdStatus(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	showSystem := fs.Bool("show-system", false, "include ignored system ports")
	if err := fs.Parse(permuteArgs(fs, args)); err != nil {
		return err
	}

	c := client.New("")
	if err := c.EnsureDaemon(ctx); err != nil {
		return err
	}
	snap, err := c.State(ctx, *showSystem)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(snap)
	}

	fmt.Printf("Port Authority v%s  (pool %d–%d, %d/%d blocks used)\n",
		snap.Health.Version, snap.Pool.Start, snap.Pool.End, snap.Pool.UsedBlocks, snap.Pool.TotalBlocks)
	fmt.Printf("Active: %d  Idle/Reserved: %d  Warnings: %d\n",
		len(snap.ActiveProjects), len(snap.IdleProjects), snap.Health.WarningCount)

	if len(snap.Unmanaged) > 0 {
		fmt.Println("\nUNMANAGED / DRIFT:")
		for _, ug := range snap.Unmanaged {
			fmt.Printf("  ! %s (%s)\n", ug.ProjectName, ug.ProjectPath)
			for _, li := range ug.Listeners {
				fmt.Printf("      :%d  %s (PID %d)\n", li.Port, orDefault(li.Framework, li.Command), li.PID)
			}
		}
	}
	if len(snap.ActiveProjects) > 0 {
		fmt.Println("\nACTIVE PROJECTS:")
		for _, pg := range snap.ActiveProjects {
			printProjectGroup(pg, "  ")
		}
	}
	if len(snap.IdleProjects) > 0 {
		fmt.Println("\nIDLE / RESERVED:")
		for _, pg := range snap.IdleProjects {
			printIdleGroup(pg, "  ")
		}
	}
	return nil
}

func printIdleGroup(pg model.ProjectGroup, indent string) {
	lockMark := ""
	if pg.Lease.Locked {
		lockMark = " [locked]"
	}
	fmt.Printf("%s• %s [%s]  %d–%d%s\n", indent, pg.Lease.Name, orDefault(pg.Lease.Branch, "primary"), pg.Lease.RangeStart, pg.Lease.RangeEnd, lockMark)
	for _, ch := range pg.Children {
		printIdleGroup(ch, indent+"    ↳ ")
	}
}

func printProjectGroup(pg model.ProjectGroup, indent string) {
	lockMark := ""
	if pg.Lease.Locked {
		lockMark = " [locked]"
	}
	rangeStr := fmt.Sprintf("%d–%d", pg.Lease.RangeStart, pg.Lease.RangeEnd)
	if pg.Origin == model.LeaseOriginObserved || pg.Lease.RangeStart == 0 {
		rangeStr = "observed"
	}
	fmt.Printf("%s● %s [%s]  %s%s\n", indent, pg.Lease.Name, orDefault(pg.Lease.Branch, "primary"), rangeStr, lockMark)
	for _, sl := range pg.Slots {
		dot := "○"
		extra := "reserved"
		if sl.Status == "live" && sl.Listener != nil {
			dot = "●"
			extra = fmt.Sprintf("%s (PID %d)", orDefault(sl.Listener.Framework, sl.Listener.Command), sl.Listener.PID)
		}
		fmt.Printf("%s    %s %-8s :%d  %s\n", indent, dot, sl.Name, sl.Port, extra)
	}
	for _, ch := range pg.Children {
		printProjectGroup(ch, indent+"    ↳ ")
	}
}

func cmdInspect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(permuteArgs(fs, args)); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("usage: port-authority inspect <port>")
	}
	port, err := strconv.Atoi(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("invalid port %q", fs.Arg(0))
	}
	c := client.New("")
	if err := c.EnsureDaemon(ctx); err != nil {
		return err
	}
	resp, err := c.Inspect(ctx, port)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(resp)
	}
	fmt.Println(resp.Summary)
	return nil
}

func cmdStop(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	slot := fs.String("slot", "", "stop a single named slot")
	sig := fs.String("signal", "SIGTERM", "signal (SIGTERM or SIGKILL)")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(permuteArgs(fs, args)); err != nil {
		return err
	}
	req := model.StopRequest{
		Slot:   *slot,
		Signal: *sig,
		Actor:  "cli",
	}
	if fs.NArg() > 0 {
		target := fs.Arg(0)
		if strings.Contains(target, ":") && !strings.Contains(target, string(filepath.Separator)) {
			req.LeaseID = target
		} else {
			req.ProjectPath = target
		}
	} else {
		wd, _ := os.Getwd()
		req.ProjectPath = wd
	}

	c := client.New("")
	if err := c.EnsureDaemon(ctx); err != nil {
		return err
	}
	resp, err := c.Stop(ctx, req.LeaseID, req)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(resp)
	}
	fmt.Println(resp.Summary)
	return nil
}

func cmdRelease(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("release", flag.ContinueOnError)
	force := fs.Bool("force", false, "force release even if locked or live")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(permuteArgs(fs, args)); err != nil {
		return err
	}
	req := model.ReleaseRequest{
		Force: *force,
		Actor: "cli",
	}
	if fs.NArg() > 0 {
		target := fs.Arg(0)
		if strings.Contains(target, ":") && !strings.Contains(target, string(filepath.Separator)) {
			req.LeaseID = target
		} else {
			req.ProjectPath = target
		}
	} else {
		wd, _ := os.Getwd()
		req.ProjectPath = wd
	}

	c := client.New("")
	if err := c.EnsureDaemon(ctx); err != nil {
		return err
	}
	resp, err := c.Release(ctx, req.LeaseID, req)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(resp)
	}
	fmt.Println(resp.Summary)
	return nil
}

func cmdRun(ctx context.Context, args []string) error {
	// Split flags before `--` from command after `--`.
	flagArgs := args
	var cmdArgs []string
	for i, a := range args {
		if a == "--" {
			flagArgs = args[:i]
			cmdArgs = args[i+1:]
			break
		}
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	slot := fs.String("slot", "web", "service slot name to inject as PORT")
	cwd := fs.String("cwd", "", "project directory (default: current directory)")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if len(cmdArgs) == 0 {
		cmdArgs = fs.Args()
	}
	if len(cmdArgs) == 0 {
		return errors.New("usage: port-authority run [--slot web] -- <command...>")
	}

	workDir := *cwd
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			return err
		}
	}

	c := client.New("")
	if err := c.EnsureDaemon(ctx); err != nil {
		return err
	}
	claim, err := c.Claim(ctx, model.ClaimRequest{
		ProjectPath: workDir,
		Services:    []string{*slot},
		Actor:       "cli",
	})
	if err != nil {
		return err
	}
	slotPort, ok := claim.Slots[*slot]
	if !ok {
		slotPort = claim.RangeStart
	}

	finalArgs, extraEnv, _ := runner.BuildLaunchArgs(workDir, slotPort, cmdArgs)

	env := append([]string{}, os.Environ()...)
	env = append(env,
		fmt.Sprintf("PORT=%d", slotPort),
		fmt.Sprintf("PA_PROJECT_ID=%s", claim.LeaseID),
		fmt.Sprintf("PA_RANGE_START=%d", claim.RangeStart),
		fmt.Sprintf("PA_RANGE_END=%d", claim.RangeEnd),
	)
	for name, p := range claim.Slots {
		key := sanitizeEnvSlotName(name)
		env = append(env, fmt.Sprintf("PA_PORT_%s=%d", key, p))
	}
	env = append(env, extraEnv...)

	cmd := exec.Command(finalArgs[0], finalArgs[1:]...)
	cmd.Dir = workDir
	cmd.Env = env
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	configureChildProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		return err
	}

	childPID := cmd.Process.Pid
	procStart, _ := procstart.StartTime(childPID)
	runID, err := generateTokenHex(8)
	if err != nil {
		runID = fmt.Sprintf("run-%d-%d", childPID, time.Now().UnixNano())
	}

	fmt.Fprintf(os.Stderr, "[port-authority] slot %s -> http://localhost:%d\n", *slot, slotPort)

	_ = c.RegisterRun(ctx, claim.LeaseID, model.ManagedRun{
		ID:            runID,
		LeaseID:       claim.LeaseID,
		SlotName:      *slot,
		Port:          slotPort,
		PID:           childPID,
		PGID:          childPID,
		Command:       strings.Join(finalArgs, " "),
		ProcStartedAt: procStart,
	})
	defer func() {
		unregCtx, unregCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer unregCancel()
		_ = c.UnregisterRun(unregCtx, claim.LeaseID, runID)
	}()

	doneCh := make(chan struct{})
	defer close(doneCh)
	go watchBoundPort(doneCh, childPID, *slot, slotPort)

	stopFwd := forwardSignals(cmd)
	defer stopFwd()

	waitErr := cmd.Wait()
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			return exitCodeError{code: exitErr.ExitCode()}
		}
		return waitErr
	}
	return nil
}

const (
	// macOS `lsof -nP -iTCP -sTCP:LISTEN` can exceed 2s under host load (~4.6s observed).
	watchScanTimeout = 8 * time.Second
	// Allow cold-boot daemons to finish an initial scan while warm snapshots return in <10ms.
	guardSessionStartTimeout = 5 * time.Second
)

var defaultWatchBoundDelays = []time.Duration{
	1500 * time.Millisecond,
	3500 * time.Millisecond,
	6000 * time.Millisecond,
}

func watchBoundPort(doneCh <-chan struct{}, childPID int, slot string, expectedPort int) {
	watchBoundPortWithSchedule(doneCh, childPID, slot, expectedPort, defaultWatchBoundDelays, func(ctx context.Context) ([]model.LiveListener, error) {
		return discovery.NewScanner().Scan(ctx)
	}, os.Stderr)
}

func watchBoundPortWithSchedule(
	doneCh <-chan struct{},
	childPID int,
	slot string,
	expectedPort int,
	delays []time.Duration,
	scanFn func(context.Context) ([]model.LiveListener, error),
	errOut io.Writer,
) {
	if errOut == nil {
		errOut = io.Discard
	}
	for _, delay := range delays {
		timer := time.NewTimer(delay)
		select {
		case <-doneCh:
			timer.Stop()
			return
		case <-timer.C:
		}

		scanCtx, cancel := context.WithTimeout(context.Background(), watchScanTimeout)
		listeners, err := scanFn(scanCtx)
		cancel()
		if err != nil {
			continue
		}

		var boundPorts []int
		seen := map[int]bool{}
		for _, li := range listeners {
			if li.PID == childPID || (li.PGID > 1 && li.PGID == childPID) {
				if li.Port == expectedPort {
					return
				}
				if !seen[li.Port] {
					seen[li.Port] = true
					boundPorts = append(boundPorts, li.Port)
				}
			}
		}
		if len(boundPorts) > 0 {
			sort.Ints(boundPorts)
			if len(boundPorts) == 1 {
				fmt.Fprintf(errOut, "[port-authority] warning: slot %s expected port %d, but process bound port %d\n", slot, expectedPort, boundPorts[0])
			} else {
				parts := make([]string, len(boundPorts))
				for i, p := range boundPorts {
					parts[i] = strconv.Itoa(p)
				}
				fmt.Fprintf(errOut, "[port-authority] warning: slot %s expected port %d, but process bound ports %s\n", slot, expectedPort, strings.Join(parts, ", "))
			}
			return
		}
	}
}

func cmdExport(ctx context.Context, _ []string) error {
	c := client.New("")
	if err := c.EnsureDaemon(ctx); err != nil {
		return err
	}
	data, err := c.Export(ctx)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(append(data, '\n'))
	return err
}

func cmdMCP(ctx context.Context) error {
	srv := mcp.NewServer(client.New(""))
	return srv.Serve(ctx, os.Stdin, os.Stdout)
}

func cmdGuard(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "session-start" {
		return cmdGuardSessionStart(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "check" {
		args = args[1:]
	}
	fs := flag.NewFlagSet("guard check", flag.ContinueOnError)
	cwd := fs.String("cwd", "", "working directory")
	command := fs.String("cmd", "", "shell command to evaluate")
	agentName := fs.String("agent", "", "agent identifier")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(permuteArgs(fs, args)); err != nil {
		return err
	}

	cmdText := *command
	workDir := *cwd
	fromHook := false
	if cmdText == "" {
		// Support Claude Code PreToolUse JSON payload and generic hook payloads on stdin.
		stdinData, _ := io.ReadAll(io.LimitReader(os.Stdin, 256*1024))
		if len(strings.TrimSpace(string(stdinData))) > 0 {
			var hook struct {
				CWD       string `json:"cwd"`
				Command   string `json:"command"`
				ToolInput struct {
					Command string `json:"command"`
					Cmd     string `json:"cmd"`
				} `json:"tool_input"`
			}
			if json.Unmarshal(stdinData, &hook) == nil {
				fromHook = true
				switch {
				case hook.ToolInput.Command != "":
					cmdText = hook.ToolInput.Command
				case hook.ToolInput.Cmd != "":
					cmdText = hook.ToolInput.Cmd
				case hook.Command != "":
					cmdText = hook.Command
				}
				if workDir == "" {
					workDir = hook.CWD
				}
			}
		}
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}

	// Fast-path: exit 0 immediately without touching network/daemon for non-matching commands.
	if !guard.NeedsCheck(cmdText) {
		if *asJSON {
			_ = printJSON(model.GuardCheckResponse{Decision: "allow"})
		}
		return nil
	}

	// Fast-path already skipped non-matching commands above; allow enough time
	// for the daemon's batched lsof + ps reconciliation on matched commands.
	checkCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	c := client.New("")
	resp, err := c.GuardCheck(checkCtx, model.GuardCheckRequest{
		CWD:       workDir,
		Command:   cmdText,
		AgentName: *agentName,
	})
	if err != nil {
		// Default fail-open so a stopped daemon never bricks terminal/agent sessions.
		if os.Getenv("PA_GUARD_FAIL_CLOSED") == "1" {
			fmt.Fprintf(os.Stderr, "PORT AUTHORITY — BLOCKED (fail-closed): daemon unreachable (%v)\n", err)
			return exitCodeError{code: 2}
		}
		foCtx, foCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_ = c.RecordGuardFailOpen(foCtx, *agentName, cmdText, err.Error())
		foCancel()
		return nil
	}

	if *asJSON {
		_ = printJSON(resp)
		if resp.Decision == "block" {
			return exitCodeError{code: 2}
		}
		return nil
	}

	switch resp.Decision {
	case "block":
		fmt.Fprintln(os.Stderr, resp.Reason)
		return exitCodeError{code: 2}
	case "warn":
		if fromHook {
			return writePreToolUseContext(os.Stdout, resp.Reason)
		}
		fmt.Fprintln(os.Stderr, resp.Reason)
		return nil
	default:
		return nil
	}
}

func writePreToolUseContext(w io.Writer, reason string) error {
	payload := map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":      "PreToolUse",
			"permissionDecision": "allow",
			"additionalContext":  reason,
		},
	}
	return json.NewEncoder(w).Encode(payload)
}

func cmdGuardSessionStart(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("guard session-start", flag.ContinueOnError)
	cwdFlag := fs.String("cwd", "", "working directory")
	_ = fs.String("agent", "", "agent identifier")
	if err := fs.Parse(permuteArgs(fs, args)); err != nil {
		return err
	}

	workDir := *cwdFlag
	if workDir == "" {
		stdinData, _ := io.ReadAll(io.LimitReader(os.Stdin, 64*1024))
		if len(strings.TrimSpace(string(stdinData))) > 0 {
			var hook struct {
				CWD string `json:"cwd"`
			}
			if json.Unmarshal(stdinData, &hook) == nil && hook.CWD != "" {
				workDir = hook.CWD
			}
		}
	}
	if workDir == "" {
		workDir = os.Getenv("PWD")
	}
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	if workDir == "" {
		return nil
	}

	id, err := identity.Resolve(workDir, nil)
	if err != nil {
		return nil
	}

	checkCtx, cancel := context.WithTimeout(ctx, guardSessionStartTimeout)
	defer cancel()
	c := client.New("")
	snap, err := c.StateCached(checkCtx, false)
	if err != nil {
		// Fail open silently if daemon is unreachable.
		return nil
	}

	group := findProjectGroupByWorktree(snap.ActiveProjects, id.WorktreePath)
	if group == nil {
		group = findProjectGroupByWorktree(snap.IdleProjects, id.WorktreePath)
	}
	if group == nil || len(group.Slots) == 0 {
		return nil
	}

	var envLines []string
	var summaryParts []string
	for _, sl := range group.Slots {
		if sl.Port <= 0 {
			continue
		}
		envKey := "PA_PORT_" + sanitizeEnvSlotName(sl.Name)
		envLines = append(envLines, fmt.Sprintf("export %s=%d\n", envKey, sl.Port))
		stateLabel := "reserved"
		if sl.Status == "live" {
			stateLabel = "running"
		}
		summaryParts = append(summaryParts, fmt.Sprintf("%s=%d (%s)", sl.Name, sl.Port, stateLabel))
	}
	if len(summaryParts) == 0 {
		return nil
	}

	if envFile := os.Getenv("CLAUDE_ENV_FILE"); envFile != "" {
		f, err := os.OpenFile(envFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = f.WriteString(strings.Join(envLines, ""))
			_ = f.Close()
		}
	}

	additionalContext := fmt.Sprintf("Port Authority ports for %s: %s. Reuse running ports; start reserved ones with 'port-authority run --slot <slot> -- <cmd>'.",
		group.Lease.Name, strings.Join(summaryParts, ", "))
	payload := map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "SessionStart",
			"additionalContext": additionalContext,
		},
	}
	return json.NewEncoder(os.Stdout).Encode(payload)
}

func findProjectGroupByWorktree(groups []model.ProjectGroup, worktreePath string) *model.ProjectGroup {
	cleanTarget := canonicalWorktreePath(worktreePath)
	for i := range groups {
		if canonicalWorktreePath(groups[i].Lease.WorktreePath) == cleanTarget {
			return &groups[i]
		}
		if found := findProjectGroupByWorktree(groups[i].Children, cleanTarget); found != nil {
			return found
		}
	}
	return nil
}

func canonicalWorktreePath(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	if canonical, err := identity.CanonicalizePath(p); err == nil {
		return canonical
	}
	return filepath.Clean(p)
}

func sanitizeEnvSlotName(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "SERVICE"
	}
	return out
}

func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "preview exact unified diffs without writing files")
	allowDevPath := fs.Bool("allow-dev-path", false, "allow installing hook pointing to non-/Applications path")
	binary := fs.String("binary", "", "absolute path to port-authority binary (defaults to current executable)")
	if err := fs.Parse(permuteArgs(fs, args)); err != nil {
		return err
	}
	if fs.NArg() < 1 || strings.ToLower(fs.Arg(0)) != "claude" {
		return errors.New("usage: port-authority install claude [--dry-run] [--allow-dev-path] [--binary <path>]")
	}

	opts := installer.DefaultClaudeOptions()
	opts.AllowDevPath = *allowDevPath
	if *binary != "" {
		opts.BinaryPath = *binary
	} else if exe, err := os.Executable(); err == nil {
		opts.BinaryPath = exe
	}

	if *dryRun {
		preview, err := installer.Preview(opts)
		if err != nil {
			return err
		}
		fmt.Println(preview.Summary)
		for _, ch := range preview.Changes {
			if ch.Action == "noop" {
				continue
			}
			fmt.Printf("\n--- %s (%s) ---\n%s\n", ch.Path, ch.Action, ch.Diff)
		}
		return nil
	}

	res, err := installer.Install(opts)
	if err != nil {
		return err
	}
	fmt.Printf("Claude Code integration: %s\n", res.Status.Details)
	if len(res.FilesTouched) > 0 {
		fmt.Printf("Files updated: %s\n", strings.Join(res.FilesTouched, ", "))
	}
	if len(res.Backups) > 0 {
		fmt.Printf("Backups saved: %s\n", strings.Join(res.Backups, ", "))
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	return nil
}

func cmdUninstall(args []string) error {
	if len(args) < 1 || strings.ToLower(args[0]) != "claude" {
		return errors.New("usage: port-authority uninstall claude")
	}
	res, err := installer.Uninstall(installer.DefaultClaudeOptions())
	if err != nil {
		return err
	}
	fmt.Printf("Claude Code integration: %s\n", res.Status.Details)
	if len(res.Restored) > 0 {
		fmt.Printf("Restored: %s\n", strings.Join(res.Restored, ", "))
	}
	if len(res.Removed) > 0 {
		fmt.Printf("Removed entries from: %s\n", strings.Join(res.Removed, ", "))
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	return nil
}

func cmdOpen(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("open", flag.ContinueOnError)
	printURL := fs.Bool("print-url", false, "print the dashboard URL to stdout")
	noOpen := fs.Bool("no-open", false, "do not launch a browser")
	if err := fs.Parse(permuteArgs(fs, args)); err != nil {
		return err
	}

	c := client.New("")
	if err := c.EnsureDaemon(ctx); err != nil {
		return err
	}

	u := ""
	if runtime.GOOS != "windows" && os.Getenv("PA_DAEMON_PORT") == "" && os.Getenv("PA_DAEMON_HOST") == "" {
		if webURL, err := c.EnableWeb(ctx); err == nil && webURL != "" {
			u = webURL
		}
	}
	if u == "" {
		host := envOr("PA_DAEMON_HOST", "127.0.0.1")
		port := envOr("PA_DAEMON_PORT", "4040")
		tok := client.ReadDashboardToken()
		u = fmt.Sprintf("http://%s:%s/", host, port)
		if tok != "" {
			u = fmt.Sprintf("http://%s:%s/?token=%s", host, port, tok)
		}
	}
	if *printURL {
		fmt.Println(u)
	}
	if *noOpen {
		return nil
	}
	return openBrowserURL(u)
}

func cmdSetup(args []string) error {
	target := "all"
	if len(args) > 0 {
		target = strings.ToLower(args[0])
	}
	exe, err := os.Executable()
	if err != nil {
		exe = "pa"
	}
	// Prefer bare `pa` when PATH resolves to the same binary or /usr/local/bin/pa.
	if lookedUp, err := exec.LookPath("pa"); err == nil {
		if exeReal, e1 := filepath.EvalSymlinks(exe); e1 == nil {
			if pathReal, e2 := filepath.EvalSymlinks(lookedUp); e2 == nil && exeReal == pathReal {
				exe = "pa"
			}
		}
	}
	hookExe := quoteCommandPath(exe)
	mcpJSON := fmt.Sprintf(`{
  "mcpServers": {
    "port-authority": {
      "command": %q,
      "args": ["mcp"]
    }
  }
}`, exe)

	hookJSON := fmt.Sprintf(`{
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {
            "type": "command",
            "command": %q
          }
        ]
      }
    ]
  }
}`, hookExe+" guard check --agent claude-code")

	ruleSnippet := `## Port Authority
Before starting or stopping any dev server, call MCP tool claim_ports(project_path) (or run 'port-authority claim').
Bind services strictly inside the assigned contiguous range (prefer 'port-authority run --slot web -- <cmd>').
Never kill processes outside your project's leased range; use stop_ports or 'port-authority stop'.
Respect any PORT AUTHORITY refusal from the pre-command hook.`

	switch target {
	case "claude", "cursor", "antigravity", "all":
		fmt.Println("=== MCP Server Config ===")
		fmt.Println(mcpJSON)
		if target == "claude" || target == "all" {
			fmt.Println("\n=== Claude Code PreToolUse Hook (~/.claude/settings.json) ===")
			fmt.Println(hookJSON)
		}
		fmt.Println("\n=== Global Agent Rule Snippet ===")
		fmt.Println(ruleSnippet)
		return nil
	default:
		return fmt.Errorf("unknown target %q (expected claude, cursor, antigravity, or all)", target)
	}
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func flagPassed(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envIntOr(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func isLoopbackHost(host string) bool {
	h := strings.Trim(strings.ToLower(strings.TrimSpace(host)), "[]")
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func quoteCommandPath(p string) string {
	if strings.ContainsAny(p, " \t'\"\\") {
		if runtime.GOOS == "windows" {
			return `"` + strings.ReplaceAll(p, `"`, `\"`) + `"`
		}
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(p) + `"`
	}
	return p
}

// permuteArgs reorders flags ahead of positional arguments so Go's flag.FlagSet
// accepts both `pa claim --json ./dir` and `pa claim ./dir --json`.
func permuteArgs(fs *flag.FlagSet, args []string) []string {
	type boolFlag interface {
		IsBoolFlag() bool
	}
	var flags []string
	var positionals []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i:]...)
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			positionals = append(positionals, arg)
			continue
		}
		name := strings.TrimLeft(arg, "-")
		if name == "" {
			positionals = append(positionals, arg)
			continue
		}
		hasValue := false
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			name = name[:eq]
			hasValue = true
		}
		flags = append(flags, arg)
		if hasValue {
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return append(flags, positionals...)
}
