package utils

import (
	"github.com/bwmarrin/snowflake"
	"testing"
)

func TestHostnameNodeID(t *testing.T) {
	const long = "node99999999999999999999999999999999"
	if nodeIDFromHostname(long) != int64(sumString(long)%1024) {
		t.Fatal("previously valid node number changed")
	}
	for host, want := range map[string]int64{"worker-0": 0, "worker-0012": 12, "pod1023": 1023, "linyu": int64(sumString("linyu") % 1024)} {
		if got := nodeIDFromHostname(host); got != want {
			t.Errorf("%q: %d, want %d", host, got, want)
		}
	}
	for _, host := range []string{"worker-1024", "a1b90c567893", "node99999999999999999999999999999999"} {
		id := nodeIDFromHostname(host)
		if _, err := snowflake.NewNode(id); err != nil || id != nodeIDFromHostname(host) {
			t.Errorf("invalid or unstable node for %q: %d (%v)", host, id, err)
		}
	}
}
