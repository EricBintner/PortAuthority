//go:build darwin

package discovery

import (
	"bufio"
	"bytes"
	"context"
	"os/exec"
	"sort"
	"strconv"
	"strings"

	"github.com/EricBintner/PortAuthority/internal/model"
)

type DarwinScanner struct{}

func NewScanner() Scanner {
	return &DarwinScanner{}
}

func (s *DarwinScanner) Scan(ctx context.Context) ([]model.LiveListener, error) {
	cmd := exec.CommandContext(ctx, "lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-F", "pcuTn")
	out, err := cmd.Output()
	// lsof returns exit code 1 when there are zero matching sockets; ignore that if output is empty.
	if err != nil && len(bytes.TrimSpace(out)) == 0 {
		return []model.LiveListener{}, nil
	}

	listeners := ParseLsofListenOutput(string(out))
	if len(listeners) == 0 {
		return listeners, nil
	}

	// Collect unique PIDs for batched cwd and ps calls.
	pidSet := map[int]struct{}{}
	for _, li := range listeners {
		pidSet[li.PID] = struct{}{}
	}
	pids := make([]int, 0, len(pidSet))
	for pid := range pidSet {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	pidStrs := make([]string, len(pids))
	for i, pid := range pids {
		pidStrs[i] = strconv.Itoa(pid)
	}
	pidArg := strings.Join(pidStrs, ",")

	cwds := batchFetchCWDs(ctx, pidArg)
	procInfos := batchFetchPS(ctx, pidArg)

	// Cache cwd -> inferred project so multiple sockets from the same PID/dir resolve once.
	projCache := map[string][2]string{}
	for i := range listeners {
		li := &listeners[i]
		if cwd, ok := cwds[li.PID]; ok {
			li.CWD = cwd
			if cached, hit := projCache[cwd]; hit {
				li.InferredProjectPath = cached[0]
				li.InferredProjectName = cached[1]
			} else {
				pp, pn := AnnotateProjectPath(cwd)
				projCache[cwd] = [2]string{pp, pn}
				li.InferredProjectPath = pp
				li.InferredProjectName = pn
			}
		}
		if info, ok := procInfos[li.PID]; ok {
			li.PGID = info.pgid
			li.Args = info.args
		}
		li.Framework = InferFramework(li.Command, li.Args)
	}

	return listeners, nil
}

type psInfo struct {
	pgid int
	args string
}

func batchFetchCWDs(ctx context.Context, pidArg string) map[int]string {
	out, err := exec.CommandContext(ctx, "lsof", "-a", "-d", "cwd", "-p", pidArg, "-Fn").Output()
	if err != nil && len(out) == 0 {
		return map[int]string{}
	}
	return ParseLsofCWDOutput(string(out))
}

func batchFetchPS(ctx context.Context, pidArg string) map[int]psInfo {
	out, err := exec.CommandContext(ctx, "ps", "-o", "pid=,pgid=,args=", "-p", pidArg).Output()
	if err != nil && len(out) == 0 {
		return map[int]psInfo{}
	}
	return ParsePSOutput(string(out))
}

// ParseLsofListenOutput parses `lsof -nP -iTCP -sTCP:LISTEN -F pcuTn` and deduplicates by (pid, port).
func ParseLsofListenOutput(output string) []model.LiveListener {
	type key struct {
		pid  int
		port int
	}
	seen := map[key]int{}
	out := []model.LiveListener{}

	curPID := 0
	curCmd := ""
	sc := bufio.NewScanner(strings.NewReader(output))
	for sc.Scan() {
		line := sc.Text()
		if len(line) < 2 {
			continue
		}
		tag := line[0]
		val := line[1:]
		switch tag {
		case 'p':
			if pid, err := strconv.Atoi(val); err == nil {
				curPID = pid
				curCmd = ""
			}
		case 'c':
			curCmd = val
		case 'n':
			if curPID == 0 {
				continue
			}
			addr, port, ok := parseHostPort(val)
			if !ok {
				continue
			}
			k := key{pid: curPID, port: port}
			if idx, exists := seen[k]; exists {
				if !containsString(out[idx].BindAddresses, addr) {
					out[idx].BindAddresses = append(out[idx].BindAddresses, addr)
				}
				continue
			}
			seen[k] = len(out)
			out = append(out, model.LiveListener{
				Port:          port,
				Protocol:      "tcp",
				BindAddress:   addr,
				BindAddresses: []string{addr},
				PID:           curPID,
				Command:       curCmd,
			})
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].PID < out[j].PID
	})
	return out
}

// ParseLsofCWDOutput parses `lsof -a -d cwd -p <pids> -Fn`.
func ParseLsofCWDOutput(output string) map[int]string {
	res := map[int]string{}
	curPID := 0
	sc := bufio.NewScanner(strings.NewReader(output))
	for sc.Scan() {
		line := sc.Text()
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			if pid, err := strconv.Atoi(line[1:]); err == nil {
				curPID = pid
			}
		case 'n':
			if curPID > 0 {
				res[curPID] = line[1:]
			}
		}
	}
	return res
}

// ParsePSOutput parses `ps -o pid=,pgid=,args= -p <pids>`.
func ParsePSOutput(output string) map[int]psInfo {
	res := map[int]psInfo{}
	sc := bufio.NewScanner(strings.NewReader(output))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		pgid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil {
			continue
		}
		args := ""
		if len(fields) >= 3 {
			args = strings.Join(fields[2:], " ")
			if len(args) > 300 {
				args = args[:300]
			}
		}
		res[pid] = psInfo{pgid: pgid, args: args}
	}
	return res
}

func parseHostPort(raw string) (addr string, port int, ok bool) {
	// Trim trailing state annotation if any, e.g. "(LISTEN)".
	if idx := strings.IndexByte(raw, ' '); idx >= 0 {
		raw = raw[:idx]
	}
	idx := strings.LastIndexByte(raw, ':')
	if idx < 0 || idx == len(raw)-1 {
		return "", 0, false
	}
	portStr := raw[idx+1:]
	p, err := strconv.Atoi(portStr)
	if err != nil || p <= 0 || p > 65535 {
		return "", 0, false
	}
	host := raw[:idx]
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	if host == "" {
		host = "*"
	}
	return host, p, true
}

func containsString(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
