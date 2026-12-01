// Package api holds the OpenAPI contract. It is embedded in the binary, so the
// running service serves exactly the file in this folder.
package api

import _ "embed"

// OpenAPI is api/openapi.yaml.
//
//go:embed openapi.yaml
var OpenAPI []byte
