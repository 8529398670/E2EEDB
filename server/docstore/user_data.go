package docstore

import (
	models "github.com/8529398670/E2EEDB/server/models"
)

// documentsNotCopied is why an account's documents stay behind when an admin
// copies or mirrors its data into another account in the same instance.
//
// Every document is sealed under its collection's keys, and those are sealed
// in lockboxes under the owner's master key, which the server never holds.
// The server cannot open them to seal them again for another account, and a
// byte-for-byte copy would be unreadable there: the target opens its
// documents with its own master key.
//
// A transfer or a move is different: the documents go with the keyring that
// opens them, to an account with neither, so they move byte for byte and the
// person unlocks them with the same passphrase (transfer.go).
const documentsNotCopied = "end-to-end encrypted under this account's own master key, which the server never holds: " +
	"it cannot seal them again for another account, and a copy would be unreadable there"

// documentSharesNotTransferred is why what a person shared stops working when
// their account moves: an access key is a credential of the source account.
const documentSharesNotTransferred = "access keys given to others for shared folders are credentials of this account and stay behind; " +
	"they stop working once it is deleted, so share those folders again from the new account"

func init() {
	models.RegisterUserData( models.UserData{
		Name:      "documents",
		NotCopied: documentsNotCopied,
		Export:    exportDocuments,
		Import:    importDocuments,
		Left:      leftDocuments,
	} )
	models.RegisterUserDataNotCopied( "document_shares" , documentSharesNotTransferred )
}
