// Package catalogdata contains the reviewed, version-bound compatibility facts.
package catalogdata

import _ "embed"

const (
	CLIVersion           = "1.100.1"
	BundleSHA256         = "b48e2a24f8dfafb24e3c12f7ed3c31f39ac3be958725b5c72bf00045323b66dc"
	ClientCatalogVersion = "96ad9efbaa085f9589337371cae5a8896413f7ac6643ea453e61a42e3ad4fa38"
	SnapshotDate         = "2026-12-22"
)

//go:embed cli.json
var CLIJSON []byte

//go:embed provider.json
var ProviderJSON []byte
