package docstore

import (
	sql "database/sql"
	slices "slices"
	errors "errors"
	regexp "regexp"
	strconv "strconv"
	time "time"
)

// Envelope kind: the first byte of every document body. The rest of the
// body is the client's business (see README.md, "Crypto format"); the server
// only checks this byte and the minimum length, so a client sending
// something that is plainly not an envelope (plaintext JSON, say) is refused
// rather than stored.
const (
	// EnvelopeMaster is a private envelope, sealed by the account's master
	// key alone.
	EnvelopeMaster = 0x01
	// EnvelopeMasterMin is the smallest private envelope: kind byte, 16-byte
	// key id, 24-byte nonce, 16-byte tag around an empty plaintext.
	EnvelopeMasterMin = 1 + 16 + 24 + 16
	// EnvelopeCollection is a collection envelope, sealed with its
	// collection's own keys and signed: the same shape plus a 64-byte
	// Ed25519 signature.
	EnvelopeCollection    = 0x02
	EnvelopeCollectionMin = EnvelopeMasterMin + 64
)

var (
	collectionPattern = regexp.MustCompile( `^[A-Za-z0-9_-]{1,64}$` )
	docIDPattern      = regexp.MustCompile( `^[A-Za-z0-9_-]{1,128}$` )
)

// ValidCollection is whether name may name a collection.
func ValidCollection( name string ) bool { return collectionPattern.MatchString( name ) }

// ValidDocID is whether id may name a document: no dots, so an id is never
// a path segment with a meaning of its own, and never looks like a file
// name a cache (Cloudflare's, by extension) would keep.
func ValidDocID( id string ) bool { return docIDPattern.MatchString( id ) }

// ValidEnvelope is whether body looks like a private or a collection
// envelope.
func ValidEnvelope( body []byte ) bool {
	switch {
	case len( body ) >= EnvelopeMasterMin && body[ 0 ] == EnvelopeMaster:
		return true
	case len( body ) >= EnvelopeCollectionMin && body[ 0 ] == EnvelopeCollection:
		return true
	}
	return false
}

// FilePartPrefix starts the id of every file part: an encrypted piece of an
// attachment, which a client stores as a document of its own (README.md,
// "Files"). Everything treats a part as any other document, except that the
// change feed never carries its body: a client downloads a file when it is
// opened, not every file with every sync.
const FilePartPrefix = "_file_"

// Doc is one document, live or deleted. Body is nil for a tombstone, and for
// a listing that did not ask for bodies.
type Doc struct {
	Collection string
	ID         string
	Version    int64
	Seq        int64
	UpdatedAt  time.Time
	Deleted    bool
	Size       int
	Body       []byte
	// Repeated: this write or delete was already here, from an earlier send
	// of the same request, and nothing was written (sentAlready,
	// deletedAlready).
	Repeated bool
}

// Limits are what a write is checked against. QuotaBytes 0 is no quota.
// MaxCollections and MaxDepth 0 mean DefaultMaxCollections and
// DefaultMaxDepth.
type Limits struct {
	MaxDocBytes    int
	QuotaBytes     int64
	MaxCollections int
	MaxDepth       int
	// NoAutoCreate makes a write into a collection id with no folder
	// ErrNoCollection instead of making one at the top level. A scoped key's
	// writes set it: its scope was checked before the write's transaction,
	// and a folder deleted in between must not come back outside it.
	NoAutoCreate bool
	// Share is a scoped key's folder: its writes may not take that folder's
	// subtree past ShareQuotaBytes of live documents and tombstones, with
	// what the folders deleted from it still hold (0: no limit), or
	// ShareMaxCollections folders (0: no limit), so someone it was shared
	// with cannot use up the account's quota or folder limit. A scoped
	// write that the account's own limits refuse is answered with the share
	// errors too, so it does not learn the account is full.
	Share               string
	ShareQuotaBytes     int64
	ShareMaxCollections int
	// Scope is a scoped key's folder, checked again inside the write's
	// transaction (inScopeTx): the route's check runs before it, and the
	// owner may move the folder out, or a rotation cut the key off, in
	// between.
	Scope *ScopeRoot
}

// inScopeTx is ErrNoCollection unless scope's root is still the folder the
// key was made for (its Born) and every one of ids is it or under it. A nil
// scope (a full key) reaches everything.
func inScopeTx( tx *sql.Tx , user_id uint64 , scope *ScopeRoot , ids ...string ) ( err error ) {
	if scope == nil { return }
	root , found , err := readCollection( tx , user_id , scope.Root )
	if err != nil { return }
	if found == false || root.Born != scope.Born { return ErrNoCollection }
	for _ , id := range ids {
		above , walk_err := ancestors( tx , user_id , id )
		if walk_err != nil { return walk_err }
		if slices.Contains( above , scope.Root ) == false { return ErrNoCollection }
	}
	return
}

// shareSub is a WITH clause naming sub: the share's folder and every folder
// under it. It takes user_id , root , user_id.
const shareSub = `WITH RECURSIVE sub ( id ) AS (
		SELECT id FROM collections WHERE user_id = ? AND id = ?
		UNION ALL SELECT c.id FROM collections c JOIN sub ON c.parent = sub.id WHERE c.user_id = ?
	) `

// Defaults for the folder limits left at zero.
const (
	DefaultMaxCollections = 2000
	DefaultMaxDepth       = 16
)

func ( limits Limits ) maxCollections() int {
	if limits.MaxCollections > 0 { return limits.MaxCollections }
	return DefaultMaxCollections
}

func ( limits Limits ) maxDepth() int {
	if limits.MaxDepth > 0 { return limits.MaxDepth }
	return DefaultMaxDepth
}

func millis( at time.Time ) int64 { return at.UnixMilli() }
func fromMillis( ms int64 ) time.Time { return time.UnixMilli( ms ).UTC() }

// checkVersion applies a write's condition. if_version nil: unconditional. 0:
// there must be no live document. n: the live document must be at n.
func checkVersion( if_version *int64 , live bool , current int64 ) ( err error ) {
	if if_version == nil { return }
	want := *if_version
	ok := ( want == 0 && live == false ) || ( want > 0 && live && current == want )
	if ok == false {
		shown := current
		if live == false { shown = 0 }
		err = &ConflictError{ Current: shown , Live: live }
	}
	return
}

// existing is the row a write is about to replace, if any.
type existing struct {
	found   bool
	version int64
	deleted bool
	size    int
}

func readExisting( tx *sql.Tx , user_id uint64 , collection string , id string ) ( row existing , err error ) {
	var deleted int
	err = tx.QueryRow( `SELECT version , deleted , size FROM docs WHERE user_id = ? AND collection = ? AND doc_id = ?` ,
		user_id , collection , id ).Scan( &row.version , &deleted , &row.size )
	if errors.Is( err , sql.ErrNoRows ) {
		err = nil
		return
	}
	row.found = err == nil
	row.deleted = deleted != 0
	return
}

// Set writes a document, creating or replacing it, and returns its new
// metadata. The new version is one past the last, counting deletes, so a
// version number is never reused for a different ciphertext. Writing into a
// collection id the account has no folder for yet makes one at the top level,
// named after the id, so a service that never touches folders keeps working.
func ( store *Store ) Set( user_id uint64 , collection string , id string , body []byte , if_version *int64 , limits Limits ) ( doc Doc , err error ) {
	now := time.Now()
	err = store.write( func( tx *sql.Tx ) ( tx_err error ) {
		doc , tx_err = setOne( tx , user_id , collection , id , body , if_version , limits , now )
		return
	} )
	return
}

// setOne is all of Set, inside a transaction the caller holds.
func setOne( tx *sql.Tx , user_id uint64 , collection string , id string , body []byte , if_version *int64 , limits Limits , now time.Time ) ( doc Doc , err error ) {
	if err = inScopeTx( tx , user_id , limits.Scope , collection ); err != nil { return }
	if doc , err = sentAlready( tx , user_id , collection , id , body , if_version ); err != nil || doc.Repeated { return }
	created , err := ensureCollection( tx , user_id , collection , limits , now )
	if err != nil { return }
	if err = checkEnvelopeKey( tx , user_id , collection , body ); err != nil { return }
	if doc , err = setTx( tx , user_id , collection , id , body , if_version , limits , now ); err != nil { return }
	if created { err = markTree( tx , user_id , collection , doc.Seq ) }
	return
}

// sentAlready finds the write a client is sending again because it never got
// the answer: the condition no longer holds, and the live document is byte
// for byte the body being sent. Each sealing draws a random nonce, so equal
// ciphertext is the same write and never a second one that happens to say
// the same. Once anyone has replaced or deleted the document it no longer
// matches, and the write is the conflict it always was. A write with no
// condition, or one that still holds, is an ordinary write.
func sentAlready( tx *sql.Tx , user_id uint64 , collection string , id string , body []byte , if_version *int64 ) ( doc Doc , err error ) {
	if if_version == nil { return }
	doc , err = scanRepeated( tx.QueryRow( `SELECT version , seq , updated_at , size FROM docs
		WHERE user_id = ? AND collection = ? AND doc_id = ? AND deleted = 0 AND version != ? AND size = ? AND body = ?` ,
		user_id , collection , id , *if_version , len( body ) , body ) , collection , id )
	return
}

// deletedAlready is sentAlready for a delete: the tombstone is one version
// past the one it was to delete, so the delete of exactly that version is
// what left it. A tombstone a move left does not count: that document is
// still alive somewhere else.
func deletedAlready( tx *sql.Tx , user_id uint64 , collection string , id string , if_version *int64 ) ( doc Doc , err error ) {
	if if_version == nil { return }
	doc , err = scanRepeated( tx.QueryRow( `SELECT version , seq , updated_at , size FROM docs
		WHERE user_id = ? AND collection = ? AND doc_id = ? AND deleted = 1 AND moved = 0 AND version = ?` ,
		user_id , collection , id , *if_version + 1 ) , collection , id )
	doc.Deleted = doc.Repeated
	return
}

// scanRepeated reads the row sentAlready or deletedAlready looked for. No
// row leaves doc.Repeated false.
func scanRepeated( row *sql.Row , collection string , id string ) ( doc Doc , err error ) {
	var updated int64
	found := Doc{ Collection: collection , ID: id , Repeated: true }
	err = row.Scan( &found.Version , &found.Seq , &updated , &found.Size )
	if errors.Is( err , sql.ErrNoRows ) {
		err = nil
		return
	}
	if err != nil { return }
	found.UpdatedAt = fromMillis( updated )
	doc = found
	return
}

// shareUsed is what a scoped key's folder holds against the account: the
// live documents and tombstones in its subtree, and what the folders
// deleted from it still hold until it is purged (their tombstones and
// graves). Otherwise writing up to the cap and deleting the folder, over and
// over, would charge the account many times the cap.
func shareUsed( tx *sql.Tx , user_id uint64 , limits Limits ) ( used int64 , err error ) {
	err = tx.QueryRow( shareSub + `SELECT COALESCE( SUM( bytes + tombs * ? ) , 0 ) FROM usage WHERE user_id = ? AND collection IN ( SELECT id FROM sub )` ,
		user_id , limits.Share , user_id , TombstoneBytes , user_id ).Scan( &used )
	if err != nil || limits.Scope == nil { return }
	var gone int64
	err = tx.QueryRow( `WITH dead ( id ) AS ( SELECT id FROM graves WHERE user_id = ? AND instr( above , ? ) > 0 )
		SELECT ( SELECT COUNT(*) FROM dead ) * ? + COALESCE( ( SELECT SUM( tombs ) FROM usage WHERE user_id = ? AND collection IN ( SELECT id FROM dead ) ) , 0 ) * ?` ,
		user_id , graveMark( limits.Scope.Root , limits.Scope.Born ) , TombstoneBytes , user_id , TombstoneBytes ).Scan( &gone )
	used += gone
	return
}

// setTx is Set's write, inside a transaction the caller holds.
func setTx( tx *sql.Tx , user_id uint64 , collection string , id string , body []byte , if_version *int64 , limits Limits , now time.Time ) ( doc Doc , err error ) {
	if len( body ) > limits.MaxDocBytes {
		err = ErrTooLarge
		return
	}
	row , err := readExisting( tx , user_id , collection , id )
	if err != nil { return }
	live := row.found && row.deleted == false
	if err = checkVersion( if_version , live , row.version ); err != nil { return }
	// What the write frees: the live document it replaces, or the
	// tombstone it overwrites.
	var freed int64
	switch {
	case live: freed = int64( row.size )
	case row.found: freed = TombstoneBytes
	}
	if limits.QuotaBytes > 0 {
		var usage Usage
		if usage , err = readUsage( tx , user_id ); err != nil { return }
		if usage.Charged() - freed + int64( len( body ) ) > limits.QuotaBytes {
			err = ErrQuota
			if limits.Share != "" { err = ErrShareQuota }
			return
		}
	}
	if limits.Share != "" && limits.ShareQuotaBytes > 0 {
		var used int64
		if used , err = shareUsed( tx , user_id , limits ); err != nil { return }
		if used - freed + int64( len( body ) ) > limits.ShareQuotaBytes {
			err = ErrShareQuota
			return
		}
	}
	seq , err := nextSeq( tx , user_id )
	if err != nil { return }
	// A document's first version is its change number, not 1: one made
	// again after its tombstone was purged then starts above every version
	// the old one had, so a stale client's if_version never matches it.
	version := row.version + 1
	if row.found == false { version = seq }
	doc = Doc{ Collection: collection , ID: id , Version: version , Seq: seq , UpdatedAt: fromMillis( millis( now ) ) , Size: len( body ) }
	_ , err = tx.Exec( `INSERT INTO docs ( user_id , collection , doc_id , version , seq , updated_at , deleted , size , body )
		VALUES ( ? , ? , ? , ? , ? , ? , 0 , ? , ? )
		ON CONFLICT ( user_id , collection , doc_id ) DO UPDATE SET
			version = excluded.version , seq = excluded.seq , updated_at = excluded.updated_at ,
			deleted = 0 , size = excluded.size , moved = 0 , body = excluded.body` ,
		user_id , collection , id , doc.Version , seq , millis( now ) , len( body ) , body )
	return
}

// Delete leaves a tombstone: no body, the next version, a new change number,
// so a syncing client hears about it. It is purged after tombstone_days (see
// Sweep). Deleting a document that is not live is ErrNotFound. scope is a
// scoped key's folder (Limits.Scope), nil for a full key.
func ( store *Store ) Delete( user_id uint64 , collection string , id string , if_version *int64 , scope *ScopeRoot ) ( doc Doc , err error ) {
	now := time.Now()
	err = store.write( func( tx *sql.Tx ) ( tx_err error ) {
		doc , tx_err = deleteOne( tx , user_id , collection , id , if_version , scope , now )
		return
	} )
	return
}

// deleteOne is all of Delete, inside a transaction the caller holds.
func deleteOne( tx *sql.Tx , user_id uint64 , collection string , id string , if_version *int64 , scope *ScopeRoot , now time.Time ) ( doc Doc , err error ) {
	if err = inScopeTx( tx , user_id , scope , collection ); err != nil { return }
	if doc , err = deletedAlready( tx , user_id , collection , id , if_version ); err != nil || doc.Repeated { return }
	doc , err = deleteTx( tx , user_id , collection , id , if_version , now )
	return
}

// deleteTx is Delete's write, inside a transaction the caller holds.
func deleteTx( tx *sql.Tx , user_id uint64 , collection string , id string , if_version *int64 , now time.Time ) ( doc Doc , err error ) {
	row , err := readExisting( tx , user_id , collection , id )
	if err != nil { return }
	if row.found == false || row.deleted {
		err = ErrNotFound
		return
	}
	if err = checkVersion( if_version , true , row.version ); err != nil { return }
	seq , err := nextSeq( tx , user_id )
	if err != nil { return }
	doc = Doc{ Collection: collection , ID: id , Version: row.version + 1 , Seq: seq , UpdatedAt: fromMillis( millis( now ) ) , Deleted: true }
	_ , err = tx.Exec( `UPDATE docs SET version = ? , seq = ? , updated_at = ? , deleted = 1 , size = 0 , body = NULL
		WHERE user_id = ? AND collection = ? AND doc_id = ?` ,
		doc.Version , seq , millis( now ) , user_id , collection , id )
	return
}

// Get is one live document, body included.
func ( store *Store ) Get( user_id uint64 , collection string , id string ) ( doc Doc , err error ) {
	var updated int64
	err = store.read.QueryRow( `SELECT version , seq , updated_at , size , body FROM docs
		WHERE user_id = ? AND collection = ? AND doc_id = ? AND deleted = 0` ,
		user_id , collection , id ).Scan( &doc.Version , &doc.Seq , &updated , &doc.Size , &doc.Body )
	if errors.Is( err , sql.ErrNoRows ) {
		err = ErrNotFound
		return
	}
	doc.Collection = collection
	doc.ID = id
	doc.UpdatedAt = fromMillis( updated )
	return
}

// List is one page of a collection's live documents, by id, and how many
// there are in all. with_bodies includes the ciphertext. max_bytes, when
// above zero, ends the page early once its bodies add up to that much (it
// always holds at least one document), so one request cannot pull limit
// times the largest document into memory; the caller's next page carries on
// from where it stopped.
func ( store *Store ) List( user_id uint64 , collection string , offset int , limit int , with_bodies bool , max_bytes int ) ( docs []Doc , total int , err error ) {
	err = store.read.QueryRow( `SELECT COUNT(*) FROM docs WHERE user_id = ? AND collection = ? AND deleted = 0` ,
		user_id , collection ).Scan( &total )
	if err != nil { return }
	body_column := "NULL"
	if with_bodies { body_column = "body" }
	rows , err := store.read.Query( `SELECT doc_id , version , seq , updated_at , size , `+ body_column +` FROM docs
		WHERE user_id = ? AND collection = ? AND deleted = 0 ORDER BY doc_id LIMIT ? OFFSET ?` ,
		user_id , collection , limit , offset )
	if err != nil { return }
	defer rows.Close()
	docs = []Doc{}
	used := 0
	for rows.Next() {
		doc := Doc{ Collection: collection }
		var updated int64
		if err = rows.Scan( &doc.ID , &doc.Version , &doc.Seq , &updated , &doc.Size , &doc.Body ); err != nil { return }
		if with_bodies && max_bytes > 0 && len( docs ) > 0 && used + doc.Size > max_bytes { break }
		used += doc.Size
		doc.UpdatedAt = fromMillis( updated )
		docs = append( docs , doc )
	}
	err = rows.Err()
	return
}

// TombstoneBytes is what a tombstone counts against the quota until it is
// purged, so writing and deleting over and over cannot grow an account
// without limit.
const TombstoneBytes = 128

// Usage is what an account's (or a folder's) documents add up to.
type Usage struct {
	// Bytes and Docs are the live documents.
	Bytes int64
	Docs  int
	// Tombstones are the deletes not yet purged.
	Tombstones int
	// Graves are the deleted folders remembered for undo (the account's
	// usage only).
	Graves int
}

// Charged is what counts against a quota: the live documents, and
// TombstoneBytes for each tombstone and each grave, so deleting over and
// over cannot grow an account without limit.
func ( usage Usage ) Charged() int64 { return usage.Bytes + int64( usage.Tombstones + usage.Graves ) * TombstoneBytes }

// Usage is what the account's documents add up to, from the running totals
// (one row, however many documents there are).
func ( store *Store ) Usage( user_id uint64 ) ( usage Usage , err error ) {
	usage , err = scanUsage( store.read.QueryRow( usageQuery , user_id ) )
	return
}

const usageQuery = `SELECT bytes , docs , tombs , graves FROM usage WHERE user_id = ? AND collection = ''`

func readUsage( tx *sql.Tx , user_id uint64 ) ( usage Usage , err error ) {
	usage , err = scanUsage( tx.QueryRow( usageQuery , user_id ) )
	return
}

func scanUsage( row *sql.Row ) ( usage Usage , err error ) {
	err = row.Scan( &usage.Bytes , &usage.Docs , &usage.Tombstones , &usage.Graves )
	if errors.Is( err , sql.ErrNoRows ) { err = nil }
	return
}

// ChangePage is one page of an account's change feed.
type ChangePage struct {
	// Feed names the run of change numbers the page is from. It stays the
	// same until a backup is restored or the account is imported somewhere
	// (FreshFeeds), and then a client has to start again from 0.
	Feed string
	Docs []Doc
	// More: another page is waiting.
	More bool
}

// ChangesQuery is which page of the feed to read.
type ChangesQuery struct {
	// Root limits it to that folder and every folder under it as they are
	// now; "" is the whole account. A document moved out of the subtree
	// drops out of it without a tombstone.
	Root  string
	Since int64
	Limit int
	// Bodies adds each live document's ciphertext, file parts
	// (FilePartPrefix) aside. MaxBytes, when above
	// zero, then ends the page early once they add up to that much; it
	// always holds at least one change.
	Bodies   bool
	MaxBytes int
}

// Changes is what changed in an account after a change number, oldest first,
// deletes included. A client that last synced before tombstones it never saw
// were purged gets ErrSyncExpired and has to start again from 0 (a client
// starting from 0 has nothing that a missed delete could leave behind). So
// does one ahead of the account's own numbers: they went back under it, as
// when an older docs.db is copied into place by hand.
//
// The feed id, the purge horizon and the changes are read from one snapshot,
// so a sweep in between cannot purge a delete this page then leaves out.
func ( store *Store ) Changes( user_id uint64 , query ChangesQuery ) ( page ChangePage , err error ) {
	// An account that never wrote anything has no feed until it is asked.
	var known bool
	if err = store.read.QueryRow( `SELECT EXISTS ( SELECT 1 FROM counters WHERE user_id = ? )` , user_id ).Scan( &known ); err != nil { return }
	if known == false {
		if _ , err = store.db.Exec( `INSERT INTO counters ( user_id ) VALUES ( ? ) ON CONFLICT ( user_id ) DO NOTHING` , user_id ); err != nil { return }
	}
	tx , err := store.read.Begin()
	if err != nil { return }
	defer tx.Rollback()
	var latest , horizon int64
	if err = tx.QueryRow( `SELECT feed , seq , horizon FROM counters WHERE user_id = ?` , user_id ).Scan( &page.Feed , &latest , &horizon ); err != nil { return }
	if query.Since > 0 && ( query.Since < horizon || query.Since > latest ) {
		err = ErrSyncExpired
		return
	}
	body_column := "NULL"
	if query.Bodies { body_column = `CASE WHEN substr( doc_id , 1 , ` + strconv.Itoa( len( FilePartPrefix ) ) + ` ) = '` + FilePartPrefix + `' THEN NULL ELSE body END` }
	columns := `SELECT collection , doc_id , version , seq , updated_at , deleted , size , ` + body_column + ` FROM docs `
	statement := columns + `WHERE user_id = ? AND seq > ? ORDER BY seq LIMIT ?`
	arguments := []any{ user_id , query.Since , query.Limit + 1 }
	if query.Root != "" {
		statement = shareSub + columns + `WHERE user_id = ? AND seq > ? AND collection IN ( SELECT id FROM sub ) ORDER BY seq LIMIT ?`
		arguments = append( []any{ user_id , query.Root , user_id } , arguments... )
	}
	rows , err := tx.Query( statement , arguments... )
	if err != nil { return }
	defer rows.Close()
	page.Docs = []Doc{}
	used := 0
	for rows.Next() {
		var doc Doc
		var updated int64
		var deleted int
		if err = rows.Scan( &doc.Collection , &doc.ID , &doc.Version , &doc.Seq , &updated , &deleted , &doc.Size , &doc.Body ); err != nil { return }
		full := query.Bodies && query.MaxBytes > 0 && len( page.Docs ) > 0 && used + len( doc.Body ) > query.MaxBytes
		if full || len( page.Docs ) == query.Limit {
			page.More = true
			break
		}
		used += len( doc.Body )
		doc.UpdatedAt = fromMillis( updated )
		doc.Deleted = deleted != 0
		page.Docs = append( page.Docs , doc )
	}
	err = rows.Err()
	return
}

// FreshFeeds gives every account in the docs.db at path, which must not be
// in use, a new feed id. A restored backup needs it: its change numbers and
// versions go back to when it was made, and will be handed out again for
// other writes. A path with nothing there passes.
func FreshFeeds( path string ) ( err error ) {
	err = whileClosed( path , func( docs *Store ) ( fn_err error ) {
		_ , fn_err = docs.db.Exec( `UPDATE counters SET feed = lower( hex( randomblob( 16 ) ) )` )
		return
	} )
	return
}
