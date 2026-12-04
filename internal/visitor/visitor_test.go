package visitor

import (
	"testing"
	"time"
)

func TestIssueAndVerify(t *testing.T) {
	if _, err := NewIssuer([]byte("short"), time.Hour); err == nil {
		t.Error("short secret accepted")
	}
	i, _ := NewIssuer(RandomSecret(), time.Hour)
	token, _, err := i.Issue(Session{VisitorID: NewVisitorID(), TenantID: "t", Origin: "https://a.example"})
	if err != nil {
		t.Fatal(err)
	}
	s, err := i.Verify(token, false)
	if err != nil || s.TenantID != "t" || s.Origin != "https://a.example" || len(s.VisitorID) != 36 {
		t.Fatalf("%+v, %v", s, err)
	}

	// Expired: only accepted when asked for.
	i.now = func() time.Time { return time.Now().Add(-2 * time.Hour) }
	old, _, _ := i.Issue(Session{VisitorID: "v", TenantID: "t"})
	i.now = time.Now
	if _, err := i.Verify(old, false); err == nil {
		t.Error("expired token accepted")
	}
	if s, err := i.Verify(old, true); err != nil || s.VisitorID != "v" {
		t.Errorf("expired renewal: %+v, %v", s, err)
	}

	// Another secret: never accepted.
	other, _ := NewIssuer(RandomSecret(), time.Hour)
	other.now = i.now
	forged, _, _ := other.Issue(Session{VisitorID: "v", TenantID: "t"})
	if _, err := i.Verify(forged, true); err == nil {
		t.Error("token of another secret accepted")
	}
	other.now = func() time.Time { return time.Now().Add(-2 * time.Hour) }
	forged, _, _ = other.Issue(Session{VisitorID: "v", TenantID: "t"})
	if _, err := i.Verify(forged, true); err == nil {
		t.Error("expired token of another secret accepted")
	}
}
