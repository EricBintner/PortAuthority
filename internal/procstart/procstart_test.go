package procstart

import (
	"os"
	"testing"
)

func TestStartTimeSelfDeterministic(t *testing.T) {
	pid := os.Getpid()
	first, err := StartTime(pid)
	if err != nil {
		t.Fatalf("StartTime(%d) first call failed: %v", pid, err)
	}
	if first == "" {
		t.Fatalf("StartTime(%d) returned empty string", pid)
	}
	second, err := StartTime(pid)
	if err != nil {
		t.Fatalf("StartTime(%d) second call failed: %v", pid, err)
	}
	if first != second {
		t.Fatalf("StartTime(%d) not deterministic: %q != %q", pid, first, second)
	}
}

func TestStartTimeInvalidPID(t *testing.T) {
	for _, pid := range []int{-1, 0, 9999999} {
		if got, err := StartTime(pid); err == nil {
			t.Fatalf("StartTime(%d) expected error, got %q", pid, got)
		}
	}
}
