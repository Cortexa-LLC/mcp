module github.com/cortexa-llc/mcp/kglib

go 1.26.2

require (
	github.com/coder/hnsw v0.6.1
	github.com/google/uuid v1.6.0
	github.com/kuzudb/go-kuzu v0.11.3
	github.com/openai/openai-go v1.12.0
	github.com/yalue/onnxruntime_go v1.38.0
)

require (
	github.com/chewxy/math32 v1.10.1 // indirect
	github.com/google/renameio v1.0.1 // indirect
	github.com/shopspring/decimal v1.4.0 // indirect
	github.com/tidwall/gjson v1.14.4 // indirect
	github.com/tidwall/match v1.1.1 // indirect
	github.com/tidwall/pretty v1.2.1 // indirect
	github.com/tidwall/sjson v1.2.5 // indirect
	github.com/viterin/partial v1.1.0 // indirect
	github.com/viterin/vek v0.4.2 // indirect
	golang.org/x/exp v0.0.0-20240506185415-9bf2ced13842 // indirect
	golang.org/x/sys v0.29.0 // indirect
)

replace github.com/google/renameio => ../renameio-compat
