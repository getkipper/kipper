package internalpath

import (
	"slices"
	"testing"
)

func TestUsableNoAuthNeedsAPlainRoutePath(t *testing.T) {
	for routePath, usable := range map[string]bool{"": true, "/": true, "/api": true, "/api/": true, "/a%3Ab": false, "/a//b": false} {
		if got := UsableNoAuth(routePath, []string{"/hook/", "bad"}); slices.Equal(got, []string{"/hook"}) != usable {
			t.Errorf("under %q: %v, want usable %v", routePath, got, usable)
		}
	}
}

func TestNoAuthStates(t *testing.T) {
	got := NoAuthStates("/api/", []string{"/late", "/hook"}, []string{"/api/old", "/api/old/", "/api/hook", "/api/hook/", "/api/gone"})
	want := []NoAuthPath{
		{"/api/late", NoAuthPending}, {"/api/hook", NoAuthOpen}, {"/api/gone", NoAuthClosing}, {"/api/old", NoAuthClosing},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := NoAuthStates("/a%3Ab", []string{"/hook"}, nil); !slices.Equal(got, []NoAuthPath{{"/a%3Ab/hook", NoAuthPending}}) {
		t.Errorf("an entry under an unusable route path: %v", got)
	}
	if got := NoAuthStates("/", nil, nil); got != nil {
		t.Errorf("got %v for a route without entries", got)
	}
}
