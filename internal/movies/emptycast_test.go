package movies

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TMDB lists no cast for some titles (Black Mirror, Flow). That is an answer,
// not a failure: the title is kept and its page says there is no cast.
func TestExtractActors_EmptyCastIsOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id": 42009, "cast": [], "crew": []}`))
	}))
	defer srv.Close()

	actors, ok := newTestGenerateService(srv.URL).extractActors(srv.URL)
	if !ok || len(actors) != 0 {
		t.Errorf("extractActors() = %v, %v, want no actors and ok", actors, ok)
	}
}
