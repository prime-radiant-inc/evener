package hosts

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
)

func FuzzForwardedHostRead(f *testing.F) {
	f.Add(appwire.MethodEvenerHostRequest, []byte(`{"host":" m4 ","method":"`+appwire.MethodEvenerPluginList+`"}`))
	f.Add(appwire.MethodEvenerHostRequest, []byte(`{"host":"m4","method":"`+appwire.MethodEvenerMarketplaceRefresh+`"}`))
	f.Add(appwire.MethodEvenerHostRequest, []byte(`{"host":"m4","method":"`+appwire.MethodEvenerInstanceCreate+`"}`))
	f.Add(appwire.MethodEvenerHostRequest, []byte(`{invalid`))
	f.Add(appwire.MethodEvenerPluginList, []byte(`{}`))
	f.Add("", []byte(nil))

	f.Fuzz(func(t *testing.T, method string, raw []byte) {
		pool, ok := ForwardedHostRead(method, json.RawMessage(raw))
		if !ok {
			if pool != "" {
				t.Fatalf("ForwardedHostRead returned non-empty pool %q with ok=false", pool)
			}
			return
		}
		if method != appwire.MethodEvenerHostRequest {
			t.Fatalf("ForwardedHostRead admitted non-host-request method %q", method)
		}
		var forwarded appwire.HostRequestParams
		if err := json.Unmarshal(raw, &forwarded); err != nil {
			t.Fatalf("ForwardedHostRead admitted unparseable params %q: %v", raw, err)
		}
		if !appwire.IsHostRequestMethod(forwarded.Method) {
			t.Fatalf("ForwardedHostRead admitted disallowed method %q", forwarded.Method)
		}
		if IsRemoteHostAdminMutation(forwarded.Method) || forwarded.Method == appwire.MethodEvenerMarketplaceRefresh {
			t.Fatalf("ForwardedHostRead admitted serialized method %q", forwarded.Method)
		}
		if pool != strings.TrimSpace(forwarded.Host) {
			t.Fatalf("pool = %q, want trimmed host %q", pool, strings.TrimSpace(forwarded.Host))
		}
	})
}
