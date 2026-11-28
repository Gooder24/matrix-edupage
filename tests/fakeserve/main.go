// Command fakeserve runs the stand-in for edupage.org on its own, for tests outside Go (Weft's page against
// the bridge). It prints one JSON line, {"template": edupage_url, "control": address}, and serves on the
// control address GET /writes?part=… (the requests that wrote something, as {path, form}) and POST /add (one
// timeline item as JSON; answers its id). Both listen on 127.0.0.1 only; it runs until stdin closes.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"

	"github.com/Gooder24/matrix-edupage/internal/fakeedupage"
)

func main() {
	fake := fakeedupage.New()
	defer fake.Close()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/writes":
			out := []map[string]any{}
			for _, e := range fake.Writes(r.URL.Query().Get("part")) {
				out = append(out, map[string]any{"path": e.Path, "form": e.Form})
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodPost && r.URL.Path == "/add":
			var item map[string]any
			if json.NewDecoder(r.Body).Decode(&item) != nil {
				http.Error(w, `{"error":"not JSON"}`, http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]int{"id": fake.Add(item)})
		default:
			http.NotFound(w, r)
		}
	}))
	defer control.Close()
	line, _ := json.Marshal(map[string]string{"template": fake.Template(), "control": control.URL})
	fmt.Println(string(line))
	_, _ = io.Copy(io.Discard, os.Stdin)
}
