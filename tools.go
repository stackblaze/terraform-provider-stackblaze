//go:build tools

package main

// Documentation generator, pinned in go.mod: `go generate ./...` runs it.
import _ "github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs"
