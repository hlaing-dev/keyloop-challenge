package httpapi

import (
	"net/http"
	"strconv"

	"github.com/hlaing-dev/keyloop-challenge/api"
)

// Interactive API documentation at /docs: Swagger UI reading /openapi.yaml
// from this same server, so "Try it out" works on whatever port the API runs
// on and the browser never needs CORS.
//
// Swagger UI is loaded from a CDN pinned to one version, with Subresource
// Integrity hashes: if the file on the CDN ever changes, the browser refuses
// to run it. The Content-Security-Policy allows nothing else.

const swaggerUI = "https://cdn.jsdelivr.net/npm/swagger-ui-dist@5.17.14/"

const docsPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Unified Service Scheduler API</title>
<link rel="stylesheet" href="` + swaggerUI + `swagger-ui.css"
      integrity="sha384-wxLW6kwyHktdDGr6Pv1zgm/VGJh99lfUbzSn6HNHBENZlCN7W602k9VkGdxuFvPn" crossorigin="anonymous">
</head>
<body>
<div id="swagger-ui"></div>
<script src="` + swaggerUI + `swagger-ui-bundle.js"
        integrity="sha384-wmyclcVGX/WhUkdkATwhaK1X1JtiNrr2EoYJ+diV3vj4v6OC5yCeSu+yW13SYJep" crossorigin="anonymous"></script>
<script src="/docs/init.js"></script>
</body>
</html>
`

// Kept out of the page so the Content-Security-Policy needs no inline script.
// The contract's first server is http://localhost:{port} with a port variable;
// here the whole entry becomes the origin this page was loaded from (any host,
// any port), so "Try it out" always calls this API and no stale port shows.
const docsServerEntry = "url: http://localhost:{port}\n" +
	"    description: Local API started with make run (8080 by default; use the port you set with API_PORT)\n" +
	"    variables:\n" +
	"      port:\n" +
	"        default: '8080'"

var docsInit = `window.ui = SwaggerUIBundle({ dom_id: "#swagger-ui", deepLinking: true });
fetch("/openapi.yaml").then(function (r) { return r.text(); }).then(function (spec) {
  window.ui.specActions.updateSpec(spec.replace(` + strconv.Quote(docsServerEntry) + `,
    "url: " + location.origin + "\n    description: This API (the server that serves these docs)"));
});
`

// Scripts and styles only from the pinned Swagger UI folder, not all of the CDN.
const docsCSP = "default-src 'none'; script-src 'self' " + swaggerUI + "; " +
	"style-src " + swaggerUI + " 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func (s *Server) docs(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Security-Policy", docsCSP)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(docsPage))
}

func (s *Server) docsInit(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	_, _ = w.Write([]byte(docsInit))
}

func (s *Server) openAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(api.OpenAPI)
}
