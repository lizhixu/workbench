package cert

import "testing"

// The stable bind ID must depend only on the domain set (order/duplication
// insensitive), so a retried background binding rewrites one certificate-center
// row instead of appending a new failed record.
func TestBindCertIDStable(t *testing.T) {
	a := bindCertID([]string{"a.example.com", "b.example.com"})
	b := bindCertID([]string{"B.example.com", "a.example.com", "b.example.com"})
	if a != b {
		t.Fatalf("bindCertID not order/dup insensitive: %s vs %s", a, b)
	}
	if c := bindCertID([]string{"a.example.com"}); c == a {
		t.Fatalf("different domain sets must not share an ID: %s", c)
	}
	if len(a) == 0 || a[:5] != "crt_b" {
		t.Fatalf("unexpected ID shape: %s", a)
	}
}

func TestRowActiveOrIssuedProtectsPendingAndRenewing(t *testing.T) {
	h, err := NewHub(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id := bindCertID([]string{"a.example.com"})
	if h.rowActiveOrIssued(id) {
		t.Fatal("missing row must not be active or issued")
	}
	if err := h.createPendingCert(id, "acc1", []string{"a.example.com"}, ""); err != nil {
		t.Fatal(err)
	}
	if !h.rowActiveOrIssued(id) {
		t.Fatal("pending row must be protected by rowActiveOrIssued")
	}
	h.markIssueFailed(id, "failed")
	if h.rowActiveOrIssued(id) {
		t.Fatal("failed row should be reusable")
	}
}
