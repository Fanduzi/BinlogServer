// Package swaggerdocs embeds the generated OpenAPI specification without
// pulling github.com/swaggo/swag or golang.org/x/tools into the runtime binary.
package swaggerdocs

import _ "embed"

// SpecJSON holds the generated swagger.json OpenAPI specification.
//
//go:embed swagger.json
var SpecJSON []byte
