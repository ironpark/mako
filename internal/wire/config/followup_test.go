package config

import "testing"

func TestFollowUpDocument(t *testing.T) {
	doc, err := ParseDocument([]byte(`{"follow_up":"queue"}`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Config.FollowUp != FollowUpQueue {
		t.Fatalf("read %q", doc.Config.FollowUp)
	}
	doc, err = ParseDocument([]byte(`{"follow_up":"later"}`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.SectionError("follow_up") == nil {
		t.Fatal("an unknown value was taken")
	}
}
