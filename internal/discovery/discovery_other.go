//go:build !darwin

package discovery

import (
	"bufio"
	"context"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/EricBintner/PortAuthority/internal/model"
)

type CrossPlatformScanner struct{}

func NewScanner() Scanner {
	return &CrossPlatformScanner{}
}

func (s *CrossPlatformScanner) Scan(ctx context.Context) ([]model.LiveListener, error) {
	if runtime.GOOS == "windows" {
		out, err := exec.CommandContext(ctx, "netstat", "-ano", "-p", "TCP").Output()
		if err != nil {
			return []model.LiveListener{}, nil
		}
		return parseWindowsNetstat(string(out)), nil
	}
	// On Linux/BSD, attempt lsof if available.
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-F", "pcuTn").Output()
	if err != nil && len(out) == 0 {
		return []model.LiveListener{}, nil
	}
	return parseGenericLsof(string(out)), nil
}

func parseWindowsNetstat(output string) []model.LiveListener {
	type key struct {
		pid  int
		port int
	}
	seen := map[key]bool{}
	out := []model.LiveListener{}
	sc := bufio.NewScanner(strings.NewReader(output))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 || strings.ToUpper(fields[0]) != "TCP" || strings.ToUpper(fields[3]) != "LISTENING" {
			continue
		}
		local := fields[1]
		idx := strings.LastIndexByte(local, ':')
		if idx < 0 {
			continue
		}
		port, err := strconv.Atoi(local[idx+1:])
		if err != nil || port <= 0 || port > 65535 {
			continue
		}
		pid, err := strconv.Atoi(fields[4])
		if err != nil || pid <= 0 {
			continue
		}
		k := key{pid: pid, port: port}
		if seen[k] {
			continue
		}
		seen[k] = true
		host := strings.Trim(local[:idx], "[]")
		out = append(out, model.LiveListener{
			Port:          port,
			Protocol:      "tcp",
			BindAddress:   host,
			BindAddresses: []string{host},
			PID:           pid,
			Command:       "tcp-listener",
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].PID < out[j].PID
	})
	return out
}

func parseGenericLsof(output string) []model.LiveListener {
	type key struct {
		pid  int
		port int
	}
	seen := map[key]bool{}
	out := []model.LiveListener{}
	curPID := 0
	curCmd := ""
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
				curCmd = ""
			}
		case 'c':
			curCmd = line[1:]
		case 'n':
			raw := line[1:]
			if idx := strings.IndexByte(raw, ' '); idx >= 0 {
				raw = raw[:idx]
			}
			idx := strings.LastIndexByte(raw, ':')
			if idx < 0 {
				continue
			}
			p, err := strconv.Atoi(raw[idx+1:])
			if err != nil || p <= 0 || p > 65535 {
				continue
			}
			k := key{pid: curPID, port: p}
			if seen[k] {
				continue
			}
			seen[k] = true
			host := strings.Trim(raw[:idx], "[]")
			out = append(out, model.LiveListener{
				Port:          p,
				Protocol:      "tcp",
				BindAddress:   host,
				BindAddresses: []string{host},
				PID:           curPID,
				Command:       curCmd,
			})
		}
	}
	return out
}
