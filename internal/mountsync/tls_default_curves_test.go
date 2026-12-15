package mountsync

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestDefaultTLSCurvePreferencesIncludeHybridAndClassical checks the curve
// list a relayfile client actually advertises. crypto/tls selects that list
// when CurvePreferences is empty: Go 1.24 adds X25519MLKEM768 and keeps the
// classical groups Go 1.22 already offered (X25519, P-256, P-384, P-521).
func TestDefaultTLSCurvePreferencesIncludeHybridAndClassical(t *testing.T) {
	assertUnsetCurvePreferences(t, "NewSyncTransport", NewSyncTransport().TLSClientConfig)
	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T, want *http.Transport", http.DefaultTransport)
	}
	assertUnsetCurvePreferences(t, "http.DefaultTransport", defaultTransport.TLSClientConfig)

	offered := make(chan []tls.CurveID, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case offered <- append([]tls.CurveID(nil), hello.SupportedCurves...):
			default:
			}
			return nil, nil
		},
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	// Trust the test server only. CurvePreferences stays nil so the handshake
	// uses the crypto/tls default list rather than a list chosen here.
	clientConfig := &tls.Config{RootCAs: pool}
	assertUnsetCurvePreferences(t, "test client", clientConfig)

	transport := NewSyncTransport()
	transport.TLSClientConfig = clientConfig
	client := &http.Client{Transport: transport, Timeout: 0}
	response, err := client.Get(server.URL)
	if response != nil {
		response.Body.Close()
	}
	if err != nil {
		t.Fatalf("handshake request: %v", err)
	}

	select {
	case got := <-offered:
		requireCurves(t, got,
			tls.X25519MLKEM768,
			tls.X25519,
			tls.CurveP256,
			tls.CurveP384,
			tls.CurveP521,
		)
	default:
		t.Fatal("server did not observe a ClientHello")
	}
}

func assertUnsetCurvePreferences(t *testing.T, name string, config *tls.Config) {
	t.Helper()
	if config != nil && len(config.CurvePreferences) > 0 {
		t.Fatalf("%s sets CurvePreferences %v; leave the field empty so crypto/tls defaults apply", name, config.CurvePreferences)
	}
}

func requireCurves(t *testing.T, got []tls.CurveID, required ...tls.CurveID) {
	t.Helper()
	have := make(map[tls.CurveID]struct{}, len(got))
	for _, id := range got {
		have[id] = struct{}{}
	}
	for _, id := range required {
		if _, ok := have[id]; !ok {
			t.Errorf("advertised curves %v, missing %s", got, id)
		}
	}
}
