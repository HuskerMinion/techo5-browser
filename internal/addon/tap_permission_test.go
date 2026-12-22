package addon

import (
	"bufio"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5-browser/internal/cdp"
)

// TestGrantTapLoopbackSendsYouTubeOnly pins the exact Browser.setPermission calls: the
// loopback-network permission, granted, for the YouTube origins and nothing else.
func TestGrantTapLoopbackSendsYouTubeOnly(t *testing.T) {
	toR, toW := io.Pipe()
	fromR, fromW := io.Pipe()
	type call struct {
		Method string
		Params struct {
			Permissions []string `json:"permissions"`
			Permission  struct {
				Name string `json:"name"`
			} `json:"permission"`
			Setting string `json:"setting"`
			Origin  string `json:"origin"`
		}
	}
	calls := make(chan call, 8)
	go func() {
		defer fromW.Close()
		br := bufio.NewReader(toR)
		for {
			line, err := br.ReadBytes(0)
			if err != nil {
				return
			}
			var m struct {
				ID     int64           `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(line[:len(line)-1], &m) != nil {
				return
			}
			c := call{Method: m.Method}
			_ = json.Unmarshal(m.Params, &c.Params)
			calls <- c
			res := json.RawMessage(`{}`)
			if c.Params.Origin == "https://m.youtube.com" && m.Method == "Browser.setPermission" {
				// Refused: the fallback must follow, and the other origins still go.
				out, _ := json.Marshal(map[string]any{"id": m.ID, "error": map[string]any{"code": -32000, "message": "no"}})
				_, _ = fromW.Write(append(out, 0))
				continue
			}
			out, _ := json.Marshal(map[string]any{"id": m.ID, "result": res})
			_, _ = fromW.Write(append(out, 0))
		}
	}()
	c := cdp.New(fromR, toW)
	defer c.Close()

	done := make(chan struct{})
	go func() { grantTapLoopback(c); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("grantTapLoopback did not return")
	}
	close(calls)

	var got []string
	for cl := range calls {
		switch {
		case cl.Method == "Browser.setPermission" && cl.Params.Permission.Name == "loopback-network" && cl.Params.Setting == "granted":
			got = append(got, cl.Params.Origin)
		case cl.Method == "Browser.grantPermissions" && len(cl.Params.Permissions) == 1 && cl.Params.Permissions[0] == "loopbackNetwork":
			got = append(got, "fallback "+cl.Params.Origin)
		default:
			t.Fatalf("unexpected call %+v", cl)
		}
	}
	want := []string{"https://www.youtube.com", "https://m.youtube.com", "fallback https://m.youtube.com", "https://youtube.com"}
	if len(got) != len(want) {
		t.Fatalf("origins %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("origins %v, want %v", got, want)
		}
	}
}
