package measure

import "testing"

func TestParseTrace(t *testing.T) {
	ip, err := parseTrace("fl=1\nh=1.1.1.1\nip=203.0.113.7\nts=1.2\nloc=JP\n")
	if ip != "203.0.113.7" || err != nil {
		t.Errorf("got %q, %v", ip, err)
	}
	if _, err := parseTrace("<html>blocked</html>"); err == nil {
		t.Error("an answer without an IP: want an error")
	}
}
