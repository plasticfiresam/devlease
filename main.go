// Command devlease coordinates exclusive leases for iOS simulators and Android
// emulators through a shared local registry.
package main

import (
	"os"

	"github.com/plasticfiresam/devlease/internal/devlease"
)

func main() {
	os.Exit(devlease.Run(os.Args[1:]))
}
