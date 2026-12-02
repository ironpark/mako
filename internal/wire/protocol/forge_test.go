package protocol

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// A list of every pull request of a branch crosses the wire whole, and the
// fields a list of one had keep their numbers, so that a front-end that
// reads only the first item still reads the one picked.
func TestABranchsPullRequestsRoundTrip(t *testing.T) {
	ask := &ForgeList{NodeId: "n", Root: "/r", Kind: ForgePR, Current: true, AllPrs: true, Max: 10}
	sent := &ForgeItems{Forge: "github", Items: []*ForgeItem{
		{Kind: ForgePR, Number: 42, Title: "Picked", State: "OPEN", Head: "feat", Base: "main", Fork: true, HeadOwner: "me", Review: "APPROVED", Checks: "success"},
		{Kind: ForgePR, Number: 43, Title: "Draft", State: "OPEN", Draft: true, Head: "feat", Base: "release", HeadOwner: "org"},
		{Kind: ForgePR, Number: 40, Title: "Old", State: "MERGED", Head: "feat", Base: "main"},
	}}
	for _, m := range []proto.Message{ask, sent} {
		typ := TypeForgeList
		if _, ok := m.(*ForgeItems); ok {
			typ = TypeForgeItems
		}
		env, err := Encode(typ, "req", m)
		if err != nil {
			t.Fatal(err)
		}
		var wire bytes.Buffer
		if err := WriteFrame(&wire, env, false); err != nil {
			t.Fatal(err)
		}
		got, err := ReadFrame(&wire)
		if err != nil {
			t.Fatal(err)
		}
		var back proto.Message
		if typ == TypeForgeList {
			back, err = Body[*ForgeList](got)
		} else {
			back, err = Body[*ForgeItems](got)
		}
		if err != nil || !proto.Equal(back, m) {
			t.Fatalf("got %v, %v; want %v", back, err, m)
		}
	}

	// all_prs is field 9 of ForgeList; review and head_owner are 22 and 23
	// of ForgeItem, past the fields an older build knows.
	b, err := proto.Marshal(&ForgeList{AllPrs: true})
	if err != nil {
		t.Fatal(err)
	}
	if num, typ, n := protowire.ConsumeTag(b); n < 0 || num != 9 || typ != protowire.VarintType {
		t.Fatalf("all_prs is field %d of type %d; want 9, varint", num, typ)
	}
	b, err = proto.Marshal(&ForgeItem{Review: "APPROVED", HeadOwner: "me"})
	if err != nil {
		t.Fatal(err)
	}
	var nums []protowire.Number
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			t.Fatal("bad tag")
		}
		b = b[n:]
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			t.Fatal("bad value")
		}
		b = b[m:]
		nums = append(nums, num)
	}
	if len(nums) != 2 || nums[0] != 22 || nums[1] != 23 {
		t.Fatalf("review and head_owner are fields %v; want [22 23]", nums)
	}
}
