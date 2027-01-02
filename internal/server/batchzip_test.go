package server

import "testing"

func TestSafeZipPart(t *testing.T) {
	cases := map[string]string{
		"照片.jpg":          "照片.jpg",
		`a\b`:             "a_b",
		"..":              "_",
		".":               "_",
		"":                "_",
		"bad\x00name\x1f": "badname",
		"  ":              "_",
	}
	for in, want := range cases {
		if got := safeZipPart(in); got != want {
			t.Errorf("safeZipPart(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUniqueZipName(t *testing.T) {
	used := map[string]bool{}
	if got := uniqueZipName("a.jpg", used); got != "a.jpg" {
		t.Fatalf("first = %q", got)
	}
	used["a.jpg"] = true
	if got := uniqueZipName("a.jpg", used); got != "a (2).jpg" {
		t.Fatalf("second = %q", got)
	}
	used["a (2).jpg"] = true
	if got := uniqueZipName("a.jpg", used); got != "a (3).jpg" {
		t.Fatalf("third = %q", got)
	}
	used2 := map[string]bool{"dir/noext": true}
	if got := uniqueZipName("dir/noext", used2); got != "dir/noext (2)" {
		t.Fatalf("noext = %q", got)
	}
}
