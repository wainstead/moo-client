package internal

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestContinuitySubprotocolNegotiation(t *testing.T) {
	// Exercise the real HTTP upgrade, including hijacking the TCP connection.
	// Use the same HTTP error mapping as cmd/mooproxy.
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := UpgradeWebSocket(w, r)
		if err != nil {
			http.Error(w, "websocket upgrade failed", http.StatusBadRequest)
			return
		}
		conn.close()
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second

	const protocol = "moo-continuity-v1"
	for _, tc := range []struct {
		name   string
		offers []string
		want   string
	}{
		{"supported", []string{protocol}, protocol},
		{"multiple", []string{"other, " + protocol}, protocol},
		{"multiple_header_fields", []string{"other", protocol}, protocol},
		{"missing", nil, ""},
		{"unsupported", []string{"other"}, ""},
		{"case_sensitive", []string{"Moo-Continuity-v1"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, server.URL+"/ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Version", "13")
			req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			for _, offer := range tc.offers {
				req.Header.Add("Sec-WebSocket-Protocol", offer)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			selected := resp.Header.Values("Sec-WebSocket-Protocol")
			if tc.want == "" {
				if resp.StatusCode != http.StatusBadRequest || len(selected) != 0 {
					t.Fatalf("expected HTTP 400 without selection, got %s selection %q", resp.Status, selected)
				}
				return
			}
			if resp.StatusCode != http.StatusSwitchingProtocols || len(selected) != 1 || selected[0] != tc.want {
				t.Fatalf("expected HTTP 101 selecting %q, got %s selection %q", tc.want, resp.Status, selected)
			}
		})
	}
}
