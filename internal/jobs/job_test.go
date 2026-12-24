package jobs

import "testing"

func TestViewNamesUnresolvedMagnet(t *testing.T) {
	const magnet = "magnet:?xt=urn:btih:0123456789012345678901234567890123456789"
	for _, c := range []struct{ name, magnet, want string }{
		{"", magnet + "&dn=Legal+Show%20%5Btest%5D", "Legal Show [test]"},
		{"Resolved", magnet + "&dn=Legal+Show", "Resolved"},
		{"", magnet, ""},
		{"", "", ""},
	} {
		if got := (&Job{Name: c.name, Magnet: c.magnet}).View().Name; got != c.want {
			t.Errorf("name %q, magnet %q: got %q, want %q", c.name, c.magnet, got, c.want)
		}
	}
}
