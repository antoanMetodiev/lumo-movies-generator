package models

import "testing"

func TestActorHasImage(t *testing.T) {
	s := func(v string) *string { return &v }
	for _, c := range []struct {
		a    *Actor
		want bool
	}{
		{nil, false},
		{&Actor{}, false},
		{&Actor{ImageURL: s("")}, false},
		{&Actor{ImageURL: s("   ")}, false},
		{&Actor{ImageURL: s("/abc.jpg")}, true},
	} {
		if got := c.a.HasImage(); got != c.want {
			t.Errorf("HasImage(%v) = %v, want %v", c.a, got, c.want)
		}
	}
}
