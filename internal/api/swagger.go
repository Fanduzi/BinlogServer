package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"binlog_server/internal/swaggerdocs"

	"github.com/gin-gonic/gin"
	swaggerfiles "github.com/swaggo/files"
)

const swaggerInitializerJS = `window.onload = function() {
  window.ui = SwaggerUIBundle({
    url: "doc.json",
    dom_id: '#swagger-ui',
    deepLinking: true,
    docExpansion: "list",
    defaultModelsExpandDepth: 1,
    validatorUrl: null,
    presets: [
      SwaggerUIBundle.presets.apis,
      SwaggerUIStandalonePreset
    ],
    plugins: [
      SwaggerUIBundle.plugins.DownloadUrl
    ],
    layout: "StandaloneLayout"
  });
};
`

// renderSwaggerSpec patches info.version in the embedded OpenAPI JSON with the
// binary's effective build version so /swagger/doc.json matches the running build.
func renderSwaggerSpec(specJSON []byte, version string) []byte {
	v := strings.TrimSpace(version)
	if v == "" {
		v = "devel"
	}
	var doc map[string]any
	if err := json.Unmarshal(specJSON, &doc); err != nil {
		return specJSON
	}
	info, ok := doc["info"].(map[string]any)
	if !ok || info == nil {
		info = map[string]any{}
		doc["info"] = info
	}
	info["version"] = v
	out, err := json.Marshal(doc)
	if err != nil {
		return specJSON
	}
	return out
}

// newSwaggerHandler serves the Swagger UI assets from swaggo/files and the
// embedded OpenAPI JSON with runtime build version injection, avoiding any
// runtime dependency on github.com/swaggo/swag or golang.org/x/tools.
func newSwaggerHandler(version string) gin.HandlerFunc {
	spec := renderSwaggerSpec(swaggerdocs.SpecJSON, version)
	assets := http.StripPrefix("/swagger", http.FileServer(swaggerfiles.HTTP))

	return func(c *gin.Context) {
		p := c.Param("any")
		switch p {
		case "", "/":
			c.Redirect(http.StatusMovedPermanently, "/swagger/index.html")
		case "/index.html":
			c.Data(http.StatusOK, "text/html; charset=utf-8", swaggerfiles.FileIndexHTML)
		case "/swagger-initializer.js":
			c.Data(http.StatusOK, "application/javascript; charset=utf-8", []byte(swaggerInitializerJS))
		case "/doc.json":
			c.Data(http.StatusOK, "application/json; charset=utf-8", spec)
		default:
			assets.ServeHTTP(c.Writer, c.Request)
		}
	}
}
