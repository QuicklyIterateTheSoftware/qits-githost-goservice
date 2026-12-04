// Package docs holds the service's OpenAPI document, docs/openapi.yml. The
// service serves it at /githost/q/openapi, the release publishes it as
// @apidocs/qits-githost-goservice (until the cutover, qits-3154), and contracts.CheckOpenAPI (internal/contracts)
// keeps it in step with the routes.
package docs

import _ "embed"

// OpenAPI is docs/openapi.yml.
//
//go:embed openapi.yml
var OpenAPI []byte
