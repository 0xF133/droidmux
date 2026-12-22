// Package protocol defines the droidmux wire contract.
//
// The contract source of truth is protocol.fdl. droidmux_protocol.go is
// generated from it with Apache Fory's fory-compiler and serialized in Fory
// Xlang binary mode.
//
// Regenerate with:
//
//	go generate ./protocol
//
//go:generate sh -c "uv tool run --from fory-compiler foryc protocol.fdl --lang go --go_out . && gofmt -w droidmux_protocol.go"
package protocol
