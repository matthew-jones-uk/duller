package version

import (
	"slices"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		tag     string
		ok      bool
		prefix  string
		parts   []int
		variant string
	}{
		{tag: "16", ok: true, parts: []int{16}},
		{tag: "16.2-alpine", ok: true, parts: []int{16, 2}, variant: "alpine"},
		{tag: "16.2-alpine3.20", ok: true, parts: []int{16, 2}, variant: "alpine3.20"},
		{tag: "v1.2.3", ok: true, prefix: "v", parts: []int{1, 2, 3}},
		{tag: "2024.01.05", ok: true, parts: []int{2024, 1, 5}},
		{tag: "1.2.3-rc1", ok: true, parts: []int{1, 2, 3}, variant: "rc1"},
		{tag: "latest"},
		{tag: "stable-alpine"},
		{tag: "1.2."},
		{tag: "99999999999999999999"},
	}
	for _, tt := range tests {
		t.Run(tt.tag, func(t *testing.T) {
			v, ok := Parse(tt.tag)
			if ok != tt.ok {
				t.Fatalf("Parse(%q) ok = %v, want %v", tt.tag, ok, tt.ok)
			}
			if !ok {
				return
			}
			if v.Prefix != tt.prefix || v.Variant != tt.variant || !slices.Equal(v.Parts, tt.parts) {
				t.Errorf("Parse(%q) = %+v", tt.tag, v)
			}
		})
	}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		a, b []int
		want int
	}{
		{[]int{16}, []int{16, 0}, 0},
		{[]int{16, 2}, []int{16, 10}, -1},
		{[]int{17}, []int{16, 9, 9}, 1},
	}
	for _, tt := range tests {
		if got := Compare(tt.a, tt.b); got != tt.want {
			t.Errorf("Compare(%v, %v) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestIsParentOf(t *testing.T) {
	v16, _ := Parse("16")
	v162, _ := Parse("16.2")
	v1621, _ := Parse("16.2.1")
	v17, _ := Parse("17.0")
	if !v16.IsParentOf(v162) || !v16.IsParentOf(v1621) || !v162.IsParentOf(v1621) {
		t.Error("expected parent relationships")
	}
	if v16.IsParentOf(v16) || v16.IsParentOf(v17) || v162.IsParentOf(v16) {
		t.Error("unexpected parent relationship")
	}
}

func TestSortDesc(t *testing.T) {
	var vs []Version
	for _, tag := range []string{"16.2", "16.10", "16.2.1", "16"} {
		v, _ := Parse(tag)
		vs = append(vs, v)
	}
	SortDesc(vs)
	var got []string
	for _, v := range vs {
		got = append(got, v.Tag)
	}
	want := []string{"16.10", "16.2.1", "16.2", "16"}
	if !slices.Equal(got, want) {
		t.Errorf("SortDesc = %v, want %v", got, want)
	}
}

func TestConstraint(t *testing.T) {
	major := MajorConstraint(16)
	if !major.Allows([]int{16}) || !major.Allows([]int{16, 9, 9}) || major.Allows([]int{17}) || major.Allows([]int{15, 9}) {
		t.Error("MajorConstraint(16) wrong")
	}

	c, err := ParseConstraint(">=16.2, <17")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Allows([]int{16, 2}) || !c.Allows([]int{16, 4, 1}) || c.Allows([]int{16, 1}) || c.Allows([]int{17}) {
		t.Error("ParseConstraint(>=16.2 <17) wrong")
	}

	eq, err := ParseConstraint("==1.2")
	if err != nil {
		t.Fatal(err)
	}
	if !eq.Allows([]int{1, 2, 0}) || eq.Allows([]int{1, 3}) {
		t.Error("ParseConstraint(==1.2) wrong")
	}

	for _, bad := range []string{"", ">=abc", "<1.x"} {
		if _, err := ParseConstraint(bad); err == nil {
			t.Errorf("ParseConstraint(%q) expected error", bad)
		}
	}

	var zero Constraint
	if !zero.Allows([]int{1}) {
		t.Error("zero constraint should allow everything")
	}
}
