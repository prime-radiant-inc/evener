package appsource

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
)

// A file-bearing input forwarded over an auto-resumed older daemon connection
// must be refused on that same connection: the capability read and the
// mutation cannot straddle endpoints, and an absent capability reads false.
func TestFileInputGateRejectsUnsupportedDaemon(t *testing.T) {
	t.Parallel()
	for _, supported := range []bool{true, false} {
		t.Run(map[bool]string{true: "supported", false: "unsupported"}[supported], func(t *testing.T) {
			srv := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
			appserver.HandleTyped(srv.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
				return appwire.ThreadReadResponse{Thread: appwire.Thread{
					ID: "sess_file_gate",
					Evener: appwire.EvenerThread{
						Capabilities: appwire.ThreadCapabilities{SkillInput: true, CommandInput: true, FileInput: supported},
					},
				}}, nil
			})
			httpServer := httptest.NewServer(http.HandlerFunc(srv.ServeWebSocket))
			t.Cleanup(httpServer.Close)
			transport, err := appwire.DialWebSocket(t.Context(), "ws"+strings.TrimPrefix(httpServer.URL, "http"), httpServer.Client())
			if err != nil {
				t.Fatal(err)
			}
			client := appwire.NewClient(transport)
			client.Start(t.Context())
			t.Cleanup(func() { _ = client.Close() })
			if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
				t.Fatal(err)
			}
			input := []appwire.InputItem{{Type: "file", Name: "a.bin", Data: []byte("a")}}
			gateErr := gateSkillInputOnClient(t.Context(), client, "local:sess_file_gate", "", input)
			if supported {
				if gateErr != nil {
					t.Fatalf("gate rejected supported file input: %v", gateErr)
				}
				return
			}
			wire, ok := errors.AsType[appwire.WireError](gateErr)
			if !ok || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("gate on unsupported daemon = %v, want invalid params", gateErr)
			}
		})
	}
}
