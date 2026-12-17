// The server-side state of a ctx-pack/1 window import (migration 205).
// Only the mark metadata key constants land here first: the pack mark gate in
// blocks.go reads all six keys and names the same constants.
package store

// The mark metadata keys read or written by the import state path. pack_name
// and pack_uuid live in blocks.go (packNameKey/packUUIDKey) next to the write
// gates that match them; the remaining mark keys are declared here.
const (
	packVersionKey        = "pack_version"
	packIDKey             = "pack_id"
	packSHA256Key         = "pack_sha256"
	packManifestSHA256Key = "pack_manifest_sha256"
)

