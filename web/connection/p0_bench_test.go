package connection

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func BenchmarkSafeConnWriteJSON(b *testing.B) {
	var upgrader websocket.Upgrader
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	raw, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		b.Fatal(err)
	}
	sc := NewSafeConn(raw)
	defer sc.Close()

	type nodePayload struct {
		CPU   float64 `json:"cpu"`
		Ram   int64   `json:"ram"`
		Disk  int64   `json:"disk"`
		NetUp int64   `json:"net_up"`
		NetDn int64   `json:"net_dn"`
	}
	data := make(map[string]nodePayload, 50)
	for i := 0; i < 50; i++ {
		data[fmt.Sprintf("node-uuid-%04d", i)] = nodePayload{
			CPU: 25.5, Ram: 4 << 30, Disk: 20 << 30, NetUp: 123456, NetDn: 654321,
		}
	}
	msg := map[string]any{"status": "success", "data": map[string]any{"data": data}}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := sc.WriteJSON(msg); err != nil {
			b.Fatal(err)
		}
	}
}
