// Binary lintpub runs this repo's OpenTelemetry go/analysis checks as one
// standalone tool:
//
//   - lintpub (`packages/shared/otel/lintpub`): every pubsub Publish is
//     paired with a trace-context Inject
//   - spanattr (`packages/shared/otel/spanattr`): span attribute keys start
//     with `desirelines.` or name an OpenTelemetry semantic-convention
//     attribute
//
// Wired into `just go-lint` per-package and into the `go-quality` CI
// matrix. Build + run:
//
//	go build -o /tmp/lintpub ./packages/shared/cmd/lintpub
//	cd packages/dispatcher && /tmp/lintpub ./...
//
// Or via go vet's vettool protocol:
//
//	go vet -vettool=/tmp/lintpub ./...
package main

import (
	"golang.org/x/tools/go/analysis/multichecker"

	"github.com/andy-esch/desirelines/packages/shared/otel/lintpub"
	"github.com/andy-esch/desirelines/packages/shared/otel/spanattr"
)

func main() {
	multichecker.Main(lintpub.Analyzer, spanattr.Analyzer)
}
