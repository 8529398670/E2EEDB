package docstore

import (
	models "github.com/8529398670/E2EEDB/server/models"
)

// documentsNotCopied is why an account's documents stay behind when an admin
// copies or mirrors its data into another account (models.UserData).
//
// Every document is sealed under its collection's keys, and those are sealed
// in lockboxes under the owner's master key, which the server never holds.
// The server cannot open them to seal them again for another account, and a
// byte-for-byte copy would be unreadable there: the target opens its
// documents with its own master key. The folder tree is copied with neither,
// since its lockboxes are what hold the keys.
//
// The keyring (the master key sealed under the passphrase) and the access
// keys a person shares folders with are credentials, so they are never
// registered at all.
const documentsNotCopied = "end-to-end encrypted under this account's own master key, which the server never holds: " +
	"it cannot seal them again for another account, and a copy would be unreadable there"

func init() {
	models.RegisterUserDataNotCopied( "documents" , documentsNotCopied )
}
