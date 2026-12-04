// Command petalbook-engine is PetalBook's client-only engine: it serves one
// local space to the web app on this machine, as "petalbook serve --space"
// does, without any of the server's accounts, organisations, administration,
// sign-in, mail or tokens. It is what the app clients ship
// (docs/design/apps.md).
package main

import (
	"fmt"
	"os"
)

// version is set at build time: -ldflags "-X main.version=1.2.3", as the
// server's is, so both report the same version for one commit.
var version = "dev"

func main() {
	if err := newRoot().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
