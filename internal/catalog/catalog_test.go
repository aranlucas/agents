package catalog

import "testing"

func TestByRoute(t *testing.T) {
	if _, ok := ByRoute("oralboards"); ok {
		t.Fatal("removed oralboards route is still registered")
	}
	if _, ok := ByRoute("unknown"); ok {
		t.Fatal("ByRoute(unknown) succeeded")
	}
}
