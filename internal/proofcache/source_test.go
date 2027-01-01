package proofcache

import (
	"fmt"
	"testing"
)

func TestVerifyLinksCountsStartingLink(t *testing.T) {
	for _, tc := range []struct{ name, end, suffix string }{
		{"whole target", "real/data", ""},
		{"directory component", "real", "/data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := map[string]bool{"real/data": false, "link": false}
			dirs := map[string]bool{"real": true}
			links := map[string]string{"d1": tc.end}
			for i := 2; i <= 32; i++ {
				links[fmt.Sprintf("d%d", i)] = fmt.Sprintf("d%d", i-1)
			}
			for name := range links {
				entries[name] = false
			}
			links["link"] = "d31" + tc.suffix
			if err := verifyLinks(entries, dirs, links); err != nil {
				t.Fatalf("32 hops: %v", err)
			}
			links["link"] = "d32" + tc.suffix
			if err := verifyLinks(entries, dirs, links); err == nil {
				t.Fatal("accepted 33 hops")
			}
		})
	}
}
