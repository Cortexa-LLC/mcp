module github.com/cortexa-llc/mcp/kg

go 1.26.2

exclude github.com/smacker/go-tree-sitter/javascript v0.0.1

require (
	github.com/coreos/go-oidc/v3 v3.20.0
	github.com/go-jose/go-jose/v4 v4.1.4
	github.com/google/uuid v1.6.0
	github.com/kuzudb/go-kuzu v0.11.3
	github.com/ledongthuc/pdf v0.0.0-20250511090121-5959a4027728
	github.com/sabhiram/go-gitignore v0.0.0-20210923224102-525f6e181f06
	github.com/smacker/go-tree-sitter v0.0.0-20240827094217-dd81d9e9be82
	github.com/spf13/cobra v1.10.2
)

require (
	github.com/coder/hnsw v0.6.1 // indirect
	github.com/openai/openai-go v1.12.0 // indirect
	github.com/yalue/onnxruntime_go v1.38.0 // indirect
	golang.org/x/oauth2 v0.36.0 // indirect
)

require (
	github.com/chewxy/math32 v1.10.1 // indirect
	github.com/cortexa-llc/mcp/kglib v0.1.0
	github.com/google/renameio v1.0.1 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/shopspring/decimal v1.4.0 // indirect
	github.com/spf13/pflag v1.0.9 // indirect
	github.com/tidwall/gjson v1.14.4 // indirect
	github.com/tidwall/match v1.1.1 // indirect
	github.com/tidwall/pretty v1.2.1 // indirect
	github.com/tidwall/sjson v1.2.5 // indirect
	github.com/viterin/partial v1.1.0 // indirect
	github.com/viterin/vek v0.4.2 // indirect
	golang.org/x/exp v0.0.0-20240506185415-9bf2ced13842 // indirect
	golang.org/x/sys v0.29.0 // indirect
)

replace github.com/cortexa-llc/mcp/kglib => ../kglib

replace github.com/google/renameio => ../renameio-compat
