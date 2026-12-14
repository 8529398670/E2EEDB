package docstore

import (
	sql "database/sql"
	fmt "fmt"
	log "log"
	os "os"
	sort "sort"
	strings "strings"
	sync "sync"
	time "time"

	db "github.com/8529398670/E2EEDB/server/db"
	models "github.com/8529398670/E2EEDB/server/models"
)

// An account's documents move with it to another instance or server
// (models.UserData Export, Import and Left; spec AUTH-79..89, INST-42..46).
//
// The server cannot open any of it, and does not need to: the keyring, the
// lockboxes and the document envelopes are carried byte for byte. Nothing in
// them names the account or the server; a document's ciphertext is bound to
// its folder id and its own id, and a lockbox to its folder and parent, so
// both ids are kept. The person unlocks the moved documents with the same
// passphrase.
//
// The guardrails:
//
//   - Documents go only into an account with no keyring, no folders and no
//     live documents (409 conflict otherwise). Another keyring could not
//     open them, and two master keys cannot be merged.
//   - Ids are kept, never renamed, since the encryption is bound to them.
//     With an empty target nothing clashes; a bundle naming one folder or
//     document twice is a bad bundle.
//   - What the access keys a person shared folders with gave others does not
//     move: those keys are credentials of the source account. The
//     "document_shares" part (user_data.go) says so in not_transferred.
//
// The documents live in docs.db, outside the bolt transaction an import runs
// in. Import writes them in small batches, so a long move does not hold the
// document store's write lock against everyone else in the instance, and
// registers an undo that takes every row it wrote back out if the import is
// not kept. Until the import commits or is undone the receiving account is
// held, so the hourly sweep does not take its rows for an account that does
// not exist yet. Left removes the source's rows once the move has committed.

// TransferLimits is the receiving instance's document limits, from the
// running config (set by routes.New). Nil checks only the built-in folder
// limits.
var TransferLimits func() Limits

// transferBatch is how many rows an import writes per docs.db transaction.
const transferBatch = 256

// transferLine is one line of the documents part: exactly one of its fields
// is set. The keyring, if any, comes first, then every folder with each
// parent before its children, then the documents.
type transferLine struct {
	Keyring    *string             `json:"keyring,omitempty"`
	Collection *transferCollection `json:"collection,omitempty"`
	Doc        *transferDoc        `json:"doc,omitempty"`
}

type transferCollection struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Parent   string `json:"parent"`
	Position int    `json:"position"`
	Lock     string `json:"lock,omitempty"`
	NextLock string `json:"next_lock,omitempty"`
	Born     int64  `json:"born"`
}

type transferDoc struct {
	Collection string `json:"collection"`
	ID         string `json:"id"`
	UpdatedAt  int64  `json:"updated_at"`
	Body       []byte `json:"body"`
}

// held is every account an import is writing documents for, by docs.db
// path: Sweep leaves their rows alone.
var held = struct {
	sync.Mutex
	accounts map[ string ]map[ uint64 ]int
}{ accounts: map[ string ]map[ uint64 ]int{} }

func hold( path string , user_id uint64 ) ( release func() ) {
	held.Lock()
	if held.accounts[ path ] == nil { held.accounts[ path ] = map[ uint64 ]int{} }
	held.accounts[ path ][ user_id ]++
	held.Unlock()
	once := sync.Once{}
	release = func() {
		once.Do( func() {
			held.Lock()
			held.accounts[ path ][ user_id ]--
			if held.accounts[ path ][ user_id ] <= 0 { delete( held.accounts[ path ] , user_id ) }
			held.Unlock()
		} )
	}
	return
}

func isHeld( path string , user_id uint64 ) ( result bool ) {
	held.Lock()
	result = held.accounts[ path ][ user_id ] > 0
	held.Unlock()
	return
}

// existingFor is the document store of the instance whose database is store,
// or nil when that instance has never had a docs.db (nothing to carry or
// remove).
func existingFor( store *db.Store ) ( docs *Store , err error ) {
	if _ , stat_err := os.Stat( PathIn( store.Dir() ) ); stat_err != nil { return }
	docs , err = For( store )
	return
}

// exportDocuments writes the account's keyring, folders and live documents,
// read in one snapshot of docs.db.
func exportDocuments( tx *db.Tx , user *models.User , out *models.PartWriter ) ( err error ) {
	docs , err := existingFor( tx.Store() )
	if err != nil || docs == nil { return }
	read , err := docs.read.Begin()
	if err != nil { return }
	defer read.Rollback()

	var keyring string
	switch scan_err := read.QueryRow( `SELECT body FROM keyrings WHERE user_id = ?` , user.ID ).Scan( &keyring ); {
	case scan_err == nil:
		if err = out.Write( transferLine{ Keyring: &keyring } ); err != nil { return }
	case scan_err != sql.ErrNoRows:
		err = scan_err
		return
	}

	folders , err := exportedFolders( read , user.ID )
	if err != nil { return }
	for _ , folder := range folders {
		if err = out.Write( transferLine{ Collection: folder } ); err != nil { return }
	}

	rows , err := read.Query( `SELECT collection , doc_id , updated_at , body FROM docs
		WHERE user_id = ? AND deleted = 0 ORDER BY collection , doc_id` , user.ID )
	if err != nil { return }
	defer rows.Close()
	for rows.Next() {
		doc := &transferDoc{}
		if err = rows.Scan( &doc.Collection , &doc.ID , &doc.UpdatedAt , &doc.Body ); err != nil { return }
		if err = out.Write( transferLine{ Doc: doc } ); err != nil { return }
	}
	err = rows.Err()
	return
}

// exportedFolders is the account's folders, each parent before its children
// and siblings in their order. A folder whose parent is missing (none should
// be) goes last, where the import refuses it rather than placing it wrongly.
func exportedFolders( read *sql.Tx , user_id uint64 ) ( folders []*transferCollection , err error ) {
	rows , err := read.Query( `SELECT id , name , parent , position , lock , next_lock , born FROM collections WHERE user_id = ?` , user_id )
	if err != nil { return }
	defer rows.Close()
	children := map[ string ][]*transferCollection{}
	all := []*transferCollection{}
	for rows.Next() {
		folder := &transferCollection{}
		if err = rows.Scan( &folder.ID , &folder.Name , &folder.Parent , &folder.Position , &folder.Lock , &folder.NextLock , &folder.Born ); err != nil { return }
		children[ folder.Parent ] = append( children[ folder.Parent ] , folder )
		all = append( all , folder )
	}
	if err = rows.Err(); err != nil { return }
	for _ , list := range children {
		sort.Slice( list , func( a , b int ) bool {
			if list[ a ].Position != list[ b ].Position { return list[ a ].Position < list[ b ].Position }
			return list[ a ].ID < list[ b ].ID
		} )
	}
	placed := map[ string ]bool{}
	queue := []string{ "" }
	for len( queue ) > 0 {
		parent := queue[ 0 ]
		queue = queue[ 1: ]
		for _ , folder := range children[ parent ] {
			if placed[ folder.ID ] { continue }
			placed[ folder.ID ] = true
			folders = append( folders , folder )
			queue = append( queue , folder.ID )
		}
	}
	for _ , folder := range all {
		if placed[ folder.ID ] == false { folders = append( folders , folder ) }
	}
	return
}

// documentsImport is one import of the documents part into one account.
type documentsImport struct {
	docs     *Store
	user_id  uint64
	limits   Limits
	dry_run  bool
	depth    map[ string ]int
	names    map[ string ]bool
	seen     map[ string ]bool
	bytes    int64
	keyring  bool
	pending  []transferLine
	wrote    bool
	folders  []string
	release  func()
}

func badDocuments( format string , args ...any ) ( err error ) {
	err = models.BadBundle( "documents: " + fmt.Sprintf( format , args... ) )
	return
}

// importDocuments checks every line as the app's own write paths do, and,
// unless it is a dry run, writes them into the receiving account (see the
// top of this file for the guardrails).
func importDocuments( tx *db.Tx , user *models.User , in *models.PartReader , ids *models.IDMap , options models.CopyOptions ) ( report models.PartReport , err error ) {
	run := &documentsImport{ user_id: user.ID , dry_run: options.DryRun , depth: map[ string ]int{ "": 0 } , names: map[ string ]bool{} , seen: map[ string ]bool{} }
	if TransferLimits != nil { run.limits = TransferLimits() }
	first := true
	line := &transferLine{}
	for in.Next( line ) {
		if first {
			first = false
			if err = run.open( tx , options ); err != nil { return }
		}
		if err = run.take( line , &report ); err != nil { return }
		if len( run.pending ) >= transferBatch {
			if err = run.flush(); err != nil { return }
		}
		line = &transferLine{}
	}
	if in.Err() != nil { return }
	err = run.flush()
	return
}

// open finds the receiving instance's docs.db and refuses an account that
// already has documents of its own. A real import holds the account against
// the sweep, and undoes what it wrote unless the import is kept.
func ( run *documentsImport ) open( tx *db.Tx , options models.CopyOptions ) ( err error ) {
	if run.docs , err = For( tx.Store() ); err != nil { return }
	var has bool
	err = run.docs.read.QueryRow( `SELECT EXISTS ( SELECT 1 FROM keyrings WHERE user_id = ?1 )
		OR EXISTS ( SELECT 1 FROM collections WHERE user_id = ?1 )
		OR EXISTS ( SELECT 1 FROM docs WHERE user_id = ?1 AND deleted = 0 )` , run.user_id ).Scan( &has )
	if err != nil { return }
	if has {
		err = &models.Refusal{ Status: 409 , Code: "conflict" , Message: "this account already has documents or a keyring: documents move only into an account with none, since another keyring cannot open them" }
		return
	}
	if run.dry_run { return }
	run.release = hold( run.docs.path , run.user_id )
	tx.OnCommit( run.release )
	options.Undo( run.undo )
	return
}

// take checks one line and queues it to write.
func ( run *documentsImport ) take( line *transferLine , report *models.PartReport ) ( err error ) {
	set := 0
	if line.Keyring != nil { set++ }
	if line.Collection != nil { set++ }
	if line.Doc != nil { set++ }
	if set != 1 {
		err = badDocuments( "a line must be one keyring, folder or document" )
		return
	}
	switch {
	case line.Keyring != nil:
		if run.keyring || len( run.depth ) > 1 || len( run.seen ) > 0 {
			err = badDocuments( "the keyring must come once, first" )
			return
		}
		if len( *line.Keyring ) == 0 || len( *line.Keyring ) > KeyringMaxBytes {
			err = badDocuments( "a keyring of %d bytes" , len( *line.Keyring ) )
			return
		}
		run.keyring = true
	case line.Collection != nil:
		if err = run.takeFolder( line.Collection ); err != nil { return }
	case line.Doc != nil:
		if err = run.takeDoc( line.Doc ); err != nil { return }
		report.Copied++
	}
	run.pending = append( run.pending , *line )
	return
}

func ( run *documentsImport ) takeFolder( folder *transferCollection ) ( err error ) {
	if ValidCollection( folder.ID ) == false || ValidCollectionName( folder.Name ) == false {
		err = badDocuments( "a folder with a bad id or name" )
		return
	}
	if _ , found := run.depth[ folder.ID ]; found {
		err = badDocuments( "the folder %s twice" , folder.ID )
		return
	}
	parent_depth , found := run.depth[ folder.Parent ]
	if found == false {
		err = badDocuments( "the folder %s comes before its parent" , folder.ID )
		return
	}
	if parent_depth + 1 > run.limits.maxDepth() {
		err = &models.Refusal{ Status: 409 , Code: "conflict" , Message: "the documents' folders go deeper than this instance allows" }
		return
	}
	if len( run.depth ) - 1 >= run.limits.maxCollections() {
		err = &models.Refusal{ Status: 409 , Code: "conflict" , Message: "the documents have more folders than this instance allows" }
		return
	}
	sibling := folder.Parent + "\x00" + strings.ToLower( folder.Name )
	if run.names[ sibling ] {
		err = badDocuments( "two folders named %q in one place" , folder.Name )
		return
	}
	if folder.Lock != "" && checkLock( folder.Lock , folder.Parent ) != nil {
		err = badDocuments( "the folder %s has a bad lockbox" , folder.ID )
		return
	}
	if folder.NextLock != "" && ( folder.Lock == "" || checkLock( folder.NextLock , folder.Parent ) != nil ) {
		err = badDocuments( "the folder %s has a bad rotation lockbox" , folder.ID )
		return
	}
	if folder.Position < 0 {
		err = badDocuments( "the folder %s has a negative position" , folder.ID )
		return
	}
	run.depth[ folder.ID ] = parent_depth + 1
	run.names[ sibling ] = true
	return
}

func ( run *documentsImport ) takeDoc( doc *transferDoc ) ( err error ) {
	if _ , found := run.depth[ doc.Collection ]; found == false || doc.Collection == "" {
		err = badDocuments( "a document in a folder the bundle does not have" )
		return
	}
	if ValidDocID( doc.ID ) == false || ValidEnvelope( doc.Body ) == false || doc.UpdatedAt <= 0 {
		err = badDocuments( "a document that is not one" )
		return
	}
	key := doc.Collection + "\x00" + doc.ID
	if run.seen[ key ] {
		err = badDocuments( "the document %s/%s twice" , doc.Collection , doc.ID )
		return
	}
	run.seen[ key ] = true
	if run.limits.MaxDocBytes > 0 && len( doc.Body ) > run.limits.MaxDocBytes {
		err = &models.Refusal{ Status: 409 , Code: "conflict" , Message: "a document is larger than this instance allows" }
		return
	}
	run.bytes += int64( len( doc.Body ) )
	if run.limits.QuotaBytes > 0 && run.bytes > run.limits.QuotaBytes {
		err = &models.Refusal{ Status: 409 , Code: "conflict" , Message: "the documents are more than this instance's quota" }
		return
	}
	return
}

// flush writes what is queued, in one docs.db transaction. A dry run writes
// nothing.
func ( run *documentsImport ) flush() ( err error ) {
	if run.dry_run || len( run.pending ) == 0 {
		run.pending = nil
		return
	}
	now := millis( time.Now() )
	err = run.docs.write( func( tx *sql.Tx ) ( tx_err error ) {
		for _ , line := range run.pending {
			switch {
			case line.Keyring != nil:
				_ , tx_err = tx.Exec( `INSERT INTO keyrings ( user_id , body , version , updated_at ) VALUES ( ? , ? , 1 , ? )` , run.user_id , *line.Keyring , now )
			case line.Collection != nil:
				folder := line.Collection
				var seq int64
				if seq , tx_err = nextSeq( tx , run.user_id ); tx_err != nil { return }
				_ , tx_err = tx.Exec( `INSERT INTO collections ( user_id , id , name , parent , position , version , seq , updated_at , lock , next_lock , by_key , born )
					VALUES ( ? , ? , ? , ? , ? , 1 , ? , ? , ? , ? , '' , ? )` ,
					run.user_id , folder.ID , folder.Name , folder.Parent , folder.Position , seq , now , folder.Lock , folder.NextLock , folder.Born )
				if tx_err == nil { tx_err = markTree( tx , run.user_id , folder.ID , seq ) }
				if tx_err == nil { _ , tx_err = tx.Exec( `DELETE FROM graves WHERE user_id = ? AND id = ?` , run.user_id , folder.ID ) }
			case line.Doc != nil:
				doc := line.Doc
				var seq int64
				if seq , tx_err = nextSeq( tx , run.user_id ); tx_err != nil { return }
				_ , tx_err = tx.Exec( `INSERT INTO docs ( user_id , collection , doc_id , version , seq , updated_at , deleted , size , body )
					VALUES ( ? , ? , ? , ? , ? , ? , 0 , ? , ? )` ,
					run.user_id , doc.Collection , doc.ID , seq , seq , doc.UpdatedAt , len( doc.Body ) , doc.Body )
			}
			if tx_err != nil { return }
		}
		return
	} )
	if err != nil { return }
	run.wrote = true
	for _ , line := range run.pending {
		if line.Collection != nil { run.folders = append( run.folders , line.Collection.ID ) }
	}
	run.pending = nil
	return
}

// undo takes back every row this import wrote: the account had no keyring,
// folders or live documents before it, so what is under its folders, and
// its keyring, are this import's.
func ( run *documentsImport ) undo() {
	defer func() {
		if run.release != nil { run.release() }
	}()
	if run.wrote == false { return }
	err := run.docs.write( func( tx *sql.Tx ) ( tx_err error ) {
		for _ , id := range run.folders {
			for _ , table := range []string{ "docs" , "usage" , "collections" } {
				column := "collection"
				if table == "collections" { column = "id" }
				if _ , tx_err = tx.Exec( `DELETE FROM `+ table +` WHERE user_id = ? AND `+ column +` = ?` , run.user_id , id ); tx_err != nil { return }
			}
		}
		if run.keyring { _ , tx_err = tx.Exec( `DELETE FROM keyrings WHERE user_id = ?` , run.user_id ) }
		return
	} )
	if err != nil { log.Printf( "[docs] undoing the documents imported for account %d: %v (the sweep removes them if the account does not exist)" , run.user_id , err ) }
}

// leftDocuments removes the account's documents, folders and keyring once
// its move has committed (AUTH-89). Should that fail, the hourly sweep
// removes them, as for any deleted account.
func leftDocuments( tx *db.Tx , user *models.User ) ( err error ) {
	docs , err := existingFor( tx.Store() )
	if err != nil || docs == nil { return }
	user_id := user.ID
	tx.OnCommit( func() {
		purge_err := docs.write( func( sql_tx *sql.Tx ) ( tx_err error ) {
			for _ , table := range accountTables {
				if _ , tx_err = sql_tx.Exec( `DELETE FROM `+ table +` WHERE user_id = ?` , user_id ); tx_err != nil { return }
			}
			return
		} )
		if purge_err != nil { log.Printf( "[docs] removing the documents of account %d, which moved away: %v (the sweep will)" , user_id , purge_err ) }
	} )
	return
}
