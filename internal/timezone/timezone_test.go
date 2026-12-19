package timezone

import "testing"

func TestParse_validIANA(t *testing.T) {
	loc, ok := Parse("Europe/Moscow")
	if !ok || loc.String() != "Europe/Moscow" {
		t.Fatalf("Parse = %v %v", loc, ok)
	}
}

func TestParse_rejectsInvalid(t *testing.T) {
	if _, ok := Parse("Not/Real"); ok {
		t.Fatal("expected invalid")
	}
}
