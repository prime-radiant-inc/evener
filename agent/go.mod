module primeradiant.com/evener/agent

go 1.27.0

require (
	github.com/JohannesKaufmann/html-to-markdown/v2 v2.5.1
	github.com/bmatcuk/doublestar/v4 v4.10.0
	github.com/modelcontextprotocol/go-sdk v1.6.1
	github.com/oklog/ulid/v2 v2.1.1
	github.com/pdfcpu/pdfcpu v0.16.4
	github.com/sabhiram/go-gitignore v0.0.0-20210923224102-525f6e181f06
	github.com/santhosh-tekuri/jsonschema/v5 v5.3.1
	github.com/spf13/afero v1.15.0
	go.uber.org/goleak v1.3.0
	golang.org/x/net v0.62.0
	golang.org/x/sync v0.25.0
	golang.org/x/sys v0.50.0
	gopkg.in/yaml.v3 v3.0.1
	pgregory.net/rapid v1.3.0
	primeradiant.com/evener v0.0.0
	primeradiant.com/evener/auth v0.0.0
	primeradiant.com/evener/envvars v0.0.0
	primeradiant.com/evener/execsupport v0.0.0
	primeradiant.com/evener/fuzz v0.0.0
	primeradiant.com/evener/identifier v0.0.0
	primeradiant.com/evener/invariant v0.0.0
	primeradiant.com/evener/llm v0.0.0
)

require (
	github.com/BurntSushi/toml v1.6.0 // indirect
	github.com/JohannesKaufmann/dom v0.2.0 // indirect
	github.com/clipperhouse/uax29/v2 v2.7.0 // indirect
	github.com/coder/acp-go-sdk v0.20.0 // indirect
	github.com/coder/websocket v1.8.14 // indirect
	github.com/google/jsonschema-go v0.4.3 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/hhrutter/tiff v1.0.7 // indirect
	github.com/mattn/go-runewidth v0.0.31 // indirect
	github.com/segmentio/asm v1.1.3 // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/xdg-go/stringprep v1.0.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.58.0 // indirect
	golang.org/x/image v0.48.0 // indirect
	golang.org/x/oauth2 v0.38.0 // indirect
	golang.org/x/text v0.44.0 // indirect
)

// Remove when the required upstream revision includes https://github.com/coder/acp-go-sdk/pull/166.
replace github.com/coder/acp-go-sdk v0.20.0 => github.com/prime-radiant-inc/acp-go-sdk v0.20.1-0.20261205061844-027f8ece577d
