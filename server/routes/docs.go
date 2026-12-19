package routes

import (
	bytes "bytes"
	rand "crypto/rand"
	base64 "encoding/base64"
	json "encoding/json"
	errors "errors"
	fmt "fmt"
	strconv "strconv"
	time "time"

	fiber "github.com/gofiber/fiber/v3"

	apidoc "github.com/8529398670/E2EEDB/server/apidoc"
	docstore "github.com/8529398670/E2EEDB/server/docstore"
	logs "github.com/8529398670/E2EEDB/server/logs"
	models "github.com/8529398670/E2EEDB/server/models"
	security "github.com/8529398670/E2EEDB/server/security"
)

// The document store's routes. Every one is about the caller's own account
// and nothing else: there is no admin view of anyone's documents, because an
// admin here decides who gets in, and the documents are ciphertext nobody but
// their owner's clients can open anyway. Another account's document answers
// exactly like one that does not exist.
//
// Bodies travel as standard base64 (with padding) of the client's envelope;
// see README.md for the format. The server checks only that it is an
// envelope (docstore.ValidEnvelope) and how big it is.

// docMeta is one document's metadata: what the server knows about it.
type docMeta struct {
	Collection string    `json:"collection"`
	ID         string    `json:"id"`
	Version    int64     `json:"version" jsonschema_description:"Goes up by one on every write and delete. A new document starts at its change number (seq), so one made again after its tombstone was purged never repeats an old version."`
	Seq        int64     `json:"seq" jsonschema_description:"Change number, for GET /api/changes?since=."`
	UpdatedAt  time.Time `json:"updated_at"`
	Size       int       `json:"size" jsonschema_description:"Bytes of ciphertext; 0 for a delete."`
}

func ( docMeta ) APIName() ( name string ) { name = "DocMeta"; return }

func newDocMeta( doc docstore.Doc ) ( meta docMeta ) {
	meta = docMeta{ Collection: doc.Collection , ID: doc.ID , Version: doc.Version , Seq: doc.Seq , UpdatedAt: doc.UpdatedAt , Size: doc.Size }
	return
}

// docListRow is a document in a collection's list, with its body only when
// asked for.
type docListRow struct {
	docMeta
	Body string `json:"body,omitempty" jsonschema_description:"Only with include_body=true. Standard base64 (with padding) of the client's envelope (see Doc)."`
}

// docWithBody is one document with its ciphertext.
type docWithBody struct {
	docMeta
	Body string `json:"body" jsonschema_description:"Standard base64 (with padding) of the client's envelope. A collection envelope (what clients write): 0x02, the collection key's 16-byte id, a 24-byte nonce, XChaCha20-Poly1305 ciphertext of the JSON document, then a 64-byte Ed25519 signature. A private envelope (sealed by the master key alone, so never shareable): 0x01, the master key's id, nonce and ciphertext the same way, no signature. See README.md. The server stores it and never opens it."`
}

func ( docWithBody ) APIName() ( name string ) { name = "Doc"; return }

// docChange is a write or a delete, as the change feed and the deletes
// report it.
type docChange struct {
	docMeta
	Deleted bool `json:"deleted" jsonschema_description:"The document was deleted: drop your copy."`
}

func ( docChange ) APIName() ( name string ) { name = "DocChange"; return }

func newDocChange( doc docstore.Doc , deleted bool ) ( change docChange ) {
	change = docChange{ docMeta: newDocMeta( doc ) , Deleted: deleted }
	return
}

// docWritten is what a write answers with.
type docWritten struct {
	docMeta
	Repeated bool `json:"repeated,omitempty" jsonschema_description:"This exact write was already here, from an earlier send whose answer was lost: nothing was written again."`
}

func ( docWritten ) APIName() ( name string ) { name = "DocWritten"; return }

// docDeleted is what a delete answers with.
type docDeleted struct {
	docChange
	Repeated bool `json:"repeated,omitempty" jsonschema_description:"This exact delete was already done, by an earlier send whose answer was lost: nothing was deleted again."`
}

func ( docDeleted ) APIName() ( name string ) { name = "DocDeleted"; return }

// docFeedRow is one change in the feed, with its body only when asked for.
type docFeedRow struct {
	docChange
	Body string `json:"body,omitempty" jsonschema_description:"Only with include_body=true, and never on a delete. Standard base64 (with padding) of the client's envelope (see Doc)."`
}

func ( docFeedRow ) APIName() ( name string ) { name = "DocFeedRow"; return }

// collectionPath is the collection in a route's path.
type collectionPath struct {
	Collection string `json:"collection" path:"collection" jsonschema:"minLength=1,maxLength=64" jsonschema_description:"The collection's id: 1-64 of A-Z a-z 0-9 _ -" error:"collection must be 1-64 of A-Z a-z 0-9 _ -"`
}

// docPath is a document's collection and id in a route's path.
type docPath struct {
	collectionPath
	DocID string `json:"doc_id" path:"doc_id" jsonschema:"minLength=1,maxLength=128" jsonschema_description:"1-128 of A-Z a-z 0-9 _ - (no dots); chosen by the client, random by default." error:"id must be 1-128 of A-Z a-z 0-9 _ -"`
}

// check is what the schema cannot say: which characters an id may have.
func ( path collectionPath ) check() ( refused *refusal ) {
	if docstore.ValidCollection( path.Collection ) == false {
		refused = refuse( fiber.StatusBadRequest , "collection must be 1-64 of A-Z a-z 0-9 _ -" )
	}
	return
}

func ( path docPath ) check() ( refused *refusal ) {
	if refused = path.collectionPath.check(); refused != nil { return }
	if docstore.ValidDocID( path.DocID ) == false {
		refused = refuse( fiber.StatusBadRequest , "id must be 1-128 of A-Z a-z 0-9 _ -" )
	}
	return
}

// docs is the document store of the instance this request is bound to
// (docstore.For): never another instance's, and none for a control request.
// A store that cannot be opened panics, which the recover middleware answers
// with a 500, as security.StoreFrom does for a request bound to nothing.
func ( handlers *Handlers ) docs( c fiber.Ctx ) ( docs *docstore.Store ) {
	docs , err := docstore.For( handlers.store( c ) )
	if err != nil { panic( fmt.Errorf( "the document store: %w" , err ) ) }
	return
}

// docOwner is whose documents this request may touch: always the caller's.
func docOwner( c fiber.Ctx ) ( user_id uint64 ) {
	user_id = security.UserFrom( c ).ID
	return
}

// docScope is the caller's key scope: the one collection (and its subtree)
// a scoped API key may reach, or nil for the whole account. See
// models.APIKey.Scope; security.RestrictScopedKeys keeps such a key on these
// routes.
func docScope( c fiber.Ctx ) ( scope *models.KeyScope ) {
	if key := security.APIKeyFrom( c ); key != nil {
		scope = key.Scope
	}
	return
}

// checkScope refuses a collection outside the caller's scope, answering as
// one that does not exist, and a write through a read-only scope.
func ( handlers *Handlers ) checkScope( c fiber.Ctx , collection string , write bool ) ( refused *refusal ) {
	scope := docScope( c )
	if scope == nil { return }
	if refused = handlers.checkScopeRoot( c ); refused != nil { return }
	inside , err := handlers.docs( c ).Within( docOwner( c ) , scope.Collection , collection )
	switch {
	case err != nil:
		refused = internalFailure( err )
	case inside == false:
		refused = refuse( fiber.StatusNotFound , "no such collection" )
	case write && scope.Write == false:
		refused = refuse( fiber.StatusForbidden , "read_only" )
	}
	return
}

// checkScopeRoot refuses a scoped key whose collection is gone, or was
// deleted and made again under the same id: the key was for that one folder
// (KeyScope.Born), not for whatever later takes its id.
func ( handlers *Handlers ) checkScopeRoot( c fiber.Ctx ) ( refused *refusal ) {
	scope := docScope( c )
	if scope == nil { return }
	entry , err := handlers.docs( c ).GetCollection( docOwner( c ) , scope.Collection )
	switch {
	case errors.Is( err , docstore.ErrNoCollection ):
		refused = refuse( fiber.StatusNotFound , "no such collection" )
	case err != nil:
		refused = internalFailure( err )
	case entry.Born != scope.Born:
		refused = refuse( fiber.StatusNotFound , "no such collection" )
	}
	return
}

// docLimits is what a write is checked against, from the running config.
func ( handlers *Handlers ) docLimits() ( limits docstore.Limits ) {
	docs := handlers.cfg().Docs.Limits()
	limits = docstore.Limits{ MaxDocBytes: docs.MaxDocBytes , QuotaBytes: docs.QuotaBytes , MaxCollections: docs.MaxCollections , MaxDepth: docs.MaxDepth }
	return
}

// DocLimits is docLimits, for the documents an account transfer brings in
// (docstore.TransferLimits, set in main.go).
func ( handlers *Handlers ) DocLimits() ( limits docstore.Limits ) {
	limits = handlers.docLimits()
	return
}

// docLimitsFor is docLimits for the caller: a scoped key's writes are also
// held to what its share may grow to.
func ( handlers *Handlers ) docLimitsFor( c fiber.Ctx ) ( limits docstore.Limits ) {
	limits = handlers.docLimits()
	if scope := docScope( c ); scope != nil {
		docs := handlers.cfg().Docs
		limits.Share = scope.Collection
		limits.ShareQuotaBytes = docs.ShareQuotaBytes
		limits.ShareMaxCollections = docs.ShareMaxCollections
		limits.NoAutoCreate = true
		limits.Scope = &docstore.ScopeRoot{ Root: scope.Collection , Born: scope.Born }
	}
	return
}

// maxDepthFor is how deep folders may nest as the caller sees it. For an
// access key that counts from its own folder (depth 1), so neither this
// nor a too_deep says how deep that folder sits in the account's tree.
func ( handlers *Handlers ) maxDepthFor( c fiber.Ctx ) ( depth int , err error ) {
	depth = handlers.docLimits().MaxDepth
	if depth <= 0 { depth = docstore.DefaultMaxDepth }
	scope := docScope( c )
	if scope == nil { return }
	root_depth , err := handlers.docs( c ).Depth( docOwner( c ) , scope.Collection )
	if err != nil { return }
	depth = max( depth - root_depth + 1 , 1 )
	return
}

// docRefusalFor is docRefusal for the caller: a too_deep carries the
// max_depth the caller sees (maxDepthFor).
func ( handlers *Handlers ) docRefusalFor( c fiber.Ctx , cause error ) ( refused *refusal ) {
	if errors.Is( cause , docstore.ErrTooDeep ) {
		depth , err := handlers.maxDepthFor( c )
		if err != nil { return internalFailure( err ) }
		return refuse( fiber.StatusBadRequest , "too_deep" , fiber.Map{ "max_depth": depth } )
	}
	return handlers.docRefusal( cause )
}

// docRefusal turns what the store said no with into an answer.
func ( handlers *Handlers ) docRefusal( cause error ) ( refused *refusal ) {
	var conflict *docstore.ConflictError
	var incomplete *docstore.RotateIncomplete
	var large *docstore.DeleteTooLarge
	limits := handlers.docLimits()
	switch {
	case errors.As( cause , &conflict ):
		refused = refuse( fiber.StatusConflict , "version_conflict" , fiber.Map{ "current_version": conflict.Current , "live": conflict.Live } )
	case errors.Is( cause , docstore.ErrNotFound ):
		refused = refuse( fiber.StatusNotFound , "no such document" )
	case errors.Is( cause , docstore.ErrNoCollection ):
		refused = refuse( fiber.StatusNotFound , "no such collection" )
	case errors.Is( cause , docstore.ErrNameTaken ):
		refused = refuse( fiber.StatusConflict , "name_taken" )
	case errors.Is( cause , docstore.ErrCycle ):
		refused = refuse( fiber.StatusBadRequest , "collection_cycle" )
	case errors.Is( cause , docstore.ErrTooDeep ):
		refused = refuse( fiber.StatusBadRequest , "too_deep" , fiber.Map{ "max_depth": limits.MaxDepth } )
	case errors.Is( cause , docstore.ErrTooMany ):
		refused = refuse( fiber.StatusRequestEntityTooLarge , "too_many_collections" , fiber.Map{ "max_collections": limits.MaxCollections } )
	case errors.Is( cause , docstore.ErrLockRequired ):
		refused = refuse( fiber.StatusConflict , "lock_required" )
	case errors.Is( cause , docstore.ErrLockExists ):
		refused = refuse( fiber.StatusConflict , "lock_exists" )
	case errors.Is( cause , docstore.ErrLockMismatch ):
		refused = refuse( fiber.StatusConflict , "lock_mismatch" )
	case errors.Is( cause , docstore.ErrNotReusable ):
		refused = refuse( fiber.StatusBadRequest , "id_not_reusable" )
	case errors.Is( cause , docstore.ErrBadLock ):
		refused = refuse( fiber.StatusBadRequest , "bad_lock" )
	case errors.Is( cause , docstore.ErrRotateResealed ):
		refused = refuse( fiber.StatusConflict , "rotate_resealed" )
	case errors.Is( cause , docstore.ErrRotating ):
		refused = refuse( fiber.StatusConflict , "rotating" )
	case errors.Is( cause , docstore.ErrNotRotating ):
		refused = refuse( fiber.StatusConflict , "not_rotating" )
	case errors.Is( cause , docstore.ErrRotateParentFirst ):
		refused = refuse( fiber.StatusConflict , "rotate_parent_first" )
	case errors.Is( cause , docstore.ErrStaleKey ):
		refused = refuse( fiber.StatusConflict , "stale_key" )
	case errors.As( cause , &incomplete ):
		refused = refuse( fiber.StatusConflict , "rotate_incomplete" , fiber.Map{ "collections": incomplete.Collections , "docs": incomplete.Docs } )
	case errors.Is( cause , docstore.ErrSamePlace ):
		refused = refuse( fiber.StatusBadRequest , "same_place" )
	case errors.Is( cause , docstore.ErrTooLarge ):
		refused = refuse( fiber.StatusRequestEntityTooLarge , "doc_too_large" , fiber.Map{ "max_bytes": limits.MaxDocBytes } )
	case errors.Is( cause , docstore.ErrShareTooMany ):
		refused = refuse( fiber.StatusRequestEntityTooLarge , "share_too_many_collections" , fiber.Map{ "max_collections": handlers.cfg().Docs.ShareMaxCollections } )
	case errors.Is( cause , docstore.ErrShareQuota ):
		refused = refuse( fiber.StatusRequestEntityTooLarge , "share_quota_exceeded" , fiber.Map{ "quota_bytes": handlers.cfg().Docs.ShareQuotaBytes } )
	case errors.Is( cause , docstore.ErrQuota ):
		refused = refuse( fiber.StatusRequestEntityTooLarge , "quota_exceeded" , fiber.Map{ "quota_bytes": limits.QuotaBytes } )
	case errors.Is( cause , docstore.ErrFeedChanged ):
		refused = refuse( fiber.StatusConflict , "feed_changed" )
	case errors.Is( cause , docstore.ErrSyncExpired ):
		refused = refuse( fiber.StatusGone , "sync_expired" )
	case errors.As( cause , &large ):
		refused = refuse( fiber.StatusRequestEntityTooLarge , "delete_too_large" , fiber.Map{ "docs": large.Docs , "max_docs": handlers.cfg().Docs.Limits().MaxDeleteDocs } )
	default:
		refused = internalFailure( cause )
	}
	return
}


// collectionRow is one folder as the API shows it.
type collectionRow struct {
	ID        string    `json:"id" jsonschema_description:"What its documents are filed under and their encryption is bound to. Never changes."`
	Name      string    `json:"name" jsonschema_description:"Shown name, unique among its siblings ignoring case. A collection made by writing a document is named after its id."`
	Parent    string    `json:"parent" jsonschema_description:"The parent's id; \"\" for the top level."`
	Position  int       `json:"position" jsonschema_description:"Place among its siblings, from 0."`
	Version   int64     `json:"version" jsonschema_description:"Goes up by one on every rename or move."`
	UpdatedAt time.Time `json:"updated_at"`
	Lock      string    `json:"lock,omitempty" jsonschema_description:"The collection's lockbox: its own keys, wrapped by the client for its parent (or the master key at the top level). Opaque to the server. Absent until a client gives the collection keys. See README.md, Crypto format."`
	NextLock  string    `json:"next_lock,omitempty" jsonschema_description:"Present while its keys are being rotated: the lockbox of the new keys, wrapped like lock (for the parent's new keys, when the parent is being rotated too). Collection envelopes written meanwhile must be sealed with them. See README.md, Rotating keys."`
	// ByKey: made through someone's access key, so a client writing by id
	// can refuse to put the account's own documents there.
	ByKey string `json:"by_key,omitempty" jsonschema_description:"Present when the collection was made through an access token: the id of that scoped API key. The Go client will not write the account's own documents into such a collection unless asked to (client.AllowShared)."`
}

func ( collectionRow ) APIName() ( name string ) { name = "Collection"; return }

func newCollectionRow( entry docstore.Collection ) ( row collectionRow ) {
	row = collectionRow{ ID: entry.ID , Name: entry.Name , Parent: entry.Parent , Position: entry.Position , Version: entry.Version , UpdatedAt: entry.UpdatedAt , Lock: entry.Lock , NextLock: entry.NextLock , ByKey: entry.ByKey }
	return
}

// collectionCountedRow is a folder in the list, with what is in it.
type collectionCountedRow struct {
	collectionRow
	Count int   `json:"count" jsonschema_description:"Its own live documents, not its subfolders'."`
	Bytes int64 `json:"bytes" jsonschema_description:"Their ciphertext, in bytes."`
}

type listCollectionsReply struct {
	Collections []collectionCountedRow `json:"collections"`
	Paged
	TreeSeq        *int64 `json:"tree_seq,omitempty" jsonschema_description:"Change number of the last change to your folders; 0 if none. Left out for an access key: it would show changes outside its folder."`
	UsedBytes      int64 `json:"used_bytes" jsonschema_description:"What counts against quota_bytes: your live documents, and 128 bytes for each delete not yet purged."`
	DocCount       int   `json:"doc_count"`
	QuotaBytes     int64 `json:"quota_bytes" jsonschema_description:"0: no quota. For an access key, what its shared folder may hold."`
	MaxDocBytes    int   `json:"max_doc_bytes" jsonschema_description:"Largest one document may be, in ciphertext bytes."`
	MaxBatch       int   `json:"max_batch" jsonschema_description:"Most writes and deletes one POST /api/docs/batch may carry."`
	MaxBodyBytes   int   `json:"max_body_bytes" jsonschema_description:"Largest one request may be, as sent: the whole JSON body, base64 included. Split a batch to stay under it."`
	MaxCollections int   `json:"max_collections" jsonschema_description:"Most folders an account may have; for an access key, its shared folder (0: only the account's limit)."`
	MaxDepth       int   `json:"max_depth" jsonschema_description:"How deep folders may nest; a top-level folder is depth 1. For an access key, counted from its own folder (depth 1)."`
}

// pagedOf is the Paged of a list the database cut itself.
func pagedOf( page Page , count int , total int ) ( paged Paged ) {
	paged.Total = total
	if end := page.Offset + count; end < total {
		paged.Next = &end
	}
	return
}

// pageLimit is a Page's limit, with the default filled in.
func pageLimit( page Page ) ( limit int ) {
	limit = page.Limit
	if limit == 0 { limit = pageDefault }
	return
}

// listCollections is the caller's folders, each parent's children together
// in their order, with what the documents use against the quota.
//
// @route("GET /api/collections", summary="Your collections", tag="Documents",
//     description="Every collection (folder) in your account, each parent's children together in their order, "
//         "with what your documents use against the quota. Rebuild the tree from parent and position. tree_seq "
//         "moves on whenever a folder is made, renamed, moved or deleted.",
// )
func ( handlers *Handlers ) listCollections( c fiber.Ctx , in *Page ) ( reply *listCollectionsReply , err error ) {
	owner := docOwner( c )
	limit := pageLimit( *in )
	var collections []docstore.Collection
	var total , count int
	var used int64
	if scope := docScope( c ); scope != nil {
		if refused := handlers.checkScopeRoot( c ); refused != nil {
			err = refused
			return
		}
		collections , total , used , count , err = handlers.scopedCollections( c , owner , scope.Collection , in.Offset , limit )
		if err != nil { return }
	} else {
		if collections , total , err = handlers.docs( c ).Collections( owner , in.Offset , limit ); err != nil { return }
		usage , usage_err := handlers.docs( c ).Usage( owner )
		if usage_err != nil { return nil , usage_err }
		used , count = usage.Charged() , usage.Docs
	}
	var tree_seq *int64
	if docScope( c ) == nil {
		seq , seq_err := handlers.docs( c ).TreeSeq( owner )
		if seq_err != nil { return nil , seq_err }
		tree_seq = &seq
	}
	rows := make( []collectionCountedRow , 0 , len( collections ) )
	for _ , entry := range collections {
		rows = append( rows , collectionCountedRow{ collectionRow: newCollectionRow( entry ) , Count: entry.Count , Bytes: entry.Bytes } )
	}
	limits := handlers.docLimits()
	reply = &listCollectionsReply{
		Collections:    rows,
		Paged:          pagedOf( *in , len( rows ) , total ),
		TreeSeq:        tree_seq,
		UsedBytes:      used,
		DocCount:       count,
		QuotaBytes:     limits.QuotaBytes,
		MaxDocBytes:    limits.MaxDocBytes,
		MaxBatch:       maxBatch,
		MaxBodyBytes:   handlers.cfg().BodyLimit,
		MaxCollections: limits.MaxCollections,
		MaxDepth:       limits.MaxDepth,
	}
	if docScope( c ) != nil {
		// An access key sees its share's limits, not the account's.
		docs := handlers.cfg().Docs
		reply.QuotaBytes , reply.MaxCollections = docs.ShareQuotaBytes , docs.ShareMaxCollections
		if reply.MaxDepth , err = handlers.maxDepthFor( c ); err != nil { return nil , err }
	}
	return
}

// scopedCollections is listCollections for a scoped key: root and the
// folders under it, root shown at the top level, one page of them, and what
// their documents use against the share's quota.
func ( handlers *Handlers ) scopedCollections( c fiber.Ctx , owner uint64 , root string , offset int , limit int ) ( page []docstore.Collection , total int , used int64 , count int , err error ) {
	kept , err := handlers.docs( c ).CollectionsIn( owner , root )
	if err != nil { return }
	for index := range kept {
		entry := &kept[ index ]
		// The root shows at the top level, alone: where it sits among the
		// account's own top-level folders is not the key's business.
		if entry.ID == root { entry.Parent , entry.Position = "" , 0 }
		used += docstore.Usage{ Bytes: entry.Bytes , Tombstones: entry.Tombstones }.Charged()
		count += entry.Count
	}
	total = len( kept )
	if offset > total { offset = total }
	end := offset + limit
	if end > total { end = total }
	page = kept[ offset:end ]
	return
}

// collectionFields are what a folder write may change.
type collectionFields struct {
	Name   *string `json:"name,omitempty" jsonschema_description:"1-128 characters, no control characters, no space at either end."`
	Parent *string `json:"parent,omitempty" jsonschema_description:"Parent's id; \"\" for the top level."`
	Before *string `json:"before,omitempty" jsonschema_description:"The sibling to go in front of; \"\" or absent for the end."`
	Lock   *string `json:"lock,omitempty" jsonschema:"minLength=1,maxLength=2048" jsonschema_description:"A lockbox, wrapped by the client for parent (400 bad_lock when it is not one, or names another parent; see README.md, Lockboxes). On an update: on a collection that has none yet, or wrapped again for the new parent, which a move of a collection with a lockbox must send (409 lock_required without it), holding the same keys (409 lock_mismatch when its key_id differs). Replacing one without a move is 409 lock_exists." error:"lock must be 1-2048 bytes"`
}

type createCollectionRequest struct {
	ID string `json:"id,omitempty" jsonschema:"maxLength=64" jsonschema_description:"1-64 of A-Z a-z 0-9 _ -. Default: random. A scoped key gets a random one from the server, so it cannot take an id the account's own code writes to by name, and sends its lockbox in a second call (POST /api/collections/{id} with lock). The one id a scoped key may send is that of a folder deleted from inside its own collection, to undo the delete (400 id_not_reusable otherwise)." error:"id must be 1-64 of A-Z a-z 0-9 _ -"`
	collectionFields
}

type updateCollectionRequest struct {
	collectionPath
	collectionFields
	IfVersion *int64 `json:"if_version,omitempty" jsonschema:"minimum=1" jsonschema_description:"Change only if the collection is at this version." error:"if_version must be 1 or more"`
}

// change is the request checked and turned into what the store takes.
func ( fields collectionFields ) change( if_version *int64 ) ( change docstore.CollectionChange , refused *refusal ) {
	if fields.Name != nil && docstore.ValidCollectionName( *fields.Name ) == false {
		refused = refuse( fiber.StatusBadRequest , "name must be 1-" + strconv.Itoa( docstore.CollectionNameMax ) + " characters, with no control or invisible characters and no space at either end" )
		return
	}
	for _ , other := range []*string{ fields.Parent , fields.Before } {
		if other != nil && *other != "" && docstore.ValidCollection( *other ) == false {
			refused = refuse( fiber.StatusBadRequest , "parent and before must be \"\" or a collection id" )
			return
		}
	}
	if fields.Lock != nil && ( *fields.Lock == "" || len( *fields.Lock ) > docstore.LockMaxBytes ) {
		refused = refuse( fiber.StatusBadRequest , "lock must be 1-" + strconv.Itoa( docstore.LockMaxBytes ) + " bytes" )
		return
	}
	change = docstore.CollectionChange{ Name: fields.Name , Parent: fields.Parent , Before: fields.Before , IfVersion: if_version , Lock: fields.Lock }
	return
}

// newCollectionID is a random id for a folder the client did not name: 16
// characters of A-Z a-z 0-9, like the browser's document ids.
func newCollectionID() ( id string ) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	raw := make( []byte , 16 )
	rand.Read( raw )
	for index := range raw {
		raw[ index ] = alphabet[ int( raw[ index ] ) % len( alphabet ) ]
	}
	id = string( raw )
	return
}

// createCollection makes a folder. id is optional (random when left out);
// name defaults to the id, parent to the top level, and the folder goes in
// front of before, or at the end.
//
// @route("POST /api/collections", summary="Make a collection", tag="Documents", errors=(404, 409, 413),
//     description="A folder, empty until a document is written into it. Writing a document into an id that "
//         "has no folder also makes one, at the top level. 409 name_taken: a sibling has that name. 409 "
//         "version_conflict: the id is in use. 400 too_deep (with max_depth), 413 too_many_collections (with "
//         "max_collections).",
// )
func ( handlers *Handlers ) createCollection( c fiber.Ctx , in *createCollectionRequest ) ( reply *collectionRow , err error ) {
	change , refused := in.change( nil )
	if refused != nil {
		err = refused
		return
	}
	id := in.ID
	if id == "" {
		id = newCollectionID()
	} else if docstore.ValidCollection( id ) == false {
		err = refuse( fiber.StatusBadRequest , "id must be 1-64 of A-Z a-z 0-9 _ -" )
		return
	}
	if scope := docScope( c ); scope != nil {
		// A scoped key makes folders only inside its own, and the server
		// picks the id: one the key chose ("invoices") could be an id the
		// account's own code later writes to by name, sealing those
		// documents with keys the key's holder has. A lockbox names the id
		// it is for, so it comes in a second call, once the id is known.
		// The one id it may give is that of a folder deleted from inside its
		// own, to undo the delete.
		switch {
		case in.ID != "":
			change.ReuseIn = &docstore.ScopeRoot{ Root: scope.Collection , Born: scope.Born }
		case change.Lock != nil:
			err = refuse( fiber.StatusBadRequest , "a scoped key's new folder gets its id from the server: make it without a lock, then give it one" )
			return
		}
		parent := ""
		if change.Parent != nil { parent = *change.Parent }
		if refused := handlers.checkScope( c , parent , true ); refused != nil {
			err = refused
			return
		}
		change.ByKey = security.APIKeyFrom( c ).ID
	}
	entry , create_err := handlers.docs( c ).CreateCollection( docOwner( c ) , id , change , handlers.docLimitsFor( c ) )
	if create_err != nil {
		err = handlers.docRefusalFor( c , create_err )
		return
	}
	handlers.docsChanged( c , foldersChanged )
	row := newCollectionRow( entry )
	reply = &row
	return
}

// updateCollection renames, moves or reorders a folder: name, parent and
// before, each optional. Its documents stay as they are.
//
// @route("POST /api/collections/{collection}", summary="Rename, move or reorder a collection",
//     tag="Documents", errors=(403, 404, 409),
//     description="Give any of name, parent, before and lock. Its documents are not touched: they stay filed "
//         "under the same id. Moving a folder into itself or one of its own subfolders is 400 "
//         "collection_cycle; deeper than max_depth is 400 too_deep. A scoped key cannot rename, move or give "
//         "a lockbox to the collection it is for (403).",
// )
func ( handlers *Handlers ) updateCollection( c fiber.Ctx , in *updateCollectionRequest ) ( reply *collectionRow , err error ) {
	change , refused := in.change( in.IfVersion )
	if refused == nil { refused = in.collectionPath.check() }
	if refused == nil { refused = handlers.checkScope( c , in.Collection , true ) }
	if refused != nil {
		err = refused
		return
	}
	id := in.Collection
	if scope := docScope( c ); scope != nil && id == scope.Collection && ( change.Name != nil || change.Parent != nil || change.Before != nil || change.Lock != nil ) {
		// The folder a key is for stays where and what it is. A rename
		// would check its name against the owner's other top-level
		// folders (409 name_taken), telling the key's holder their names.
		// Its lockbox is the owner's to give: one set from the key would
		// stay (409 lock_exists), and bad_lock against 200 would confirm a
		// guess at its parent.
		err = refuse( fiber.StatusForbidden , "a scoped key cannot rename, move or give a lockbox to the collection it is for" )
		return
	}
	if docScope( c ) != nil && change.Parent != nil {
		// Others move only within it.
		if refused = handlers.checkScope( c , *change.Parent , true ); refused != nil {
			err = refused
			return
		}
	}
	entry , update_err := handlers.docs( c ).UpdateCollection( docOwner( c ) , id , change , handlers.docLimitsFor( c ) )
	if update_err != nil {
		err = handlers.docRefusalFor( c , update_err )
		return
	}
	handlers.docsChanged( c , foldersChanged )
	row := newCollectionRow( entry )
	reply = &row
	return
}

type deleteCollectionRequest struct {
	collectionPath
	IfVersion *int64 `json:"if_version,omitempty" jsonschema:"minimum=1" jsonschema_description:"Delete only if the collection is at this version." error:"if_version must be 1 or more"`
	Partial   bool   `json:"partial,omitempty" jsonschema_description:"When the folders hold more than docs.max_delete_docs live documents, delete that many of them and leave the folders (done false) instead of 413 delete_too_large. Call again until done."`
}

type deleteCollectionReply struct {
	Done        bool     `json:"done" jsonschema_description:"Everything is gone. False after a partial call that only deleted a page of the documents."`
	Collections []string `json:"collections" jsonschema_description:"Every folder removed, the one asked for first, parents before children; empty until done."`
	Docs        int      `json:"docs" jsonschema_description:"How many documents this call deleted. GET /api/changes lists their tombstones."`
}

// deleteCollection removes a folder, the folders under it and every document
// in them, each document leaving a tombstone the change feed reports.
//
// @route("POST /api/collections/{collection}/delete", summary="Delete a collection and everything in it",
//     tag="Documents", errors=(404, 409),
//     description="Removes the folder, every folder under it, and every document in them. Each document leaves "
//         "a tombstone GET /api/changes reports. More than docs.max_delete_docs live documents is 413 "
//         "delete_too_large (with docs and max_docs): send partial to delete them a page per call. To undo: make "
//         "the folders again with the same ids, then write the documents back with if_version 0.",
// )
func ( handlers *Handlers ) deleteCollection( c fiber.Ctx , in *deleteCollectionRequest ) ( reply *deleteCollectionReply , err error ) {
	refused := in.check()
	if refused == nil { refused = handlers.checkScope( c , in.Collection , true ) }
	if refused != nil {
		err = refused
		return
	}
	id := in.Collection
	if scope := docScope( c ); scope != nil && id == scope.Collection {
		err = refuse( fiber.StatusForbidden , "a scoped key cannot delete the collection it is for" )
		return
	}
	options := docstore.DeleteOptions{ IfVersion: in.IfVersion , MaxDocs: handlers.cfg().Docs.Limits().MaxDeleteDocs , Partial: in.Partial , Scope: handlers.docLimitsFor( c ).Scope }
	deleted , delete_err := handlers.docs( c ).DeleteCollection( docOwner( c ) , id , options )
	if delete_err != nil {
		err = handlers.docRefusal( delete_err )
		return
	}
	handlers.docsChanged( c , foldersChanged )
	reply = &deleteCollectionReply{ Done: deleted.Done , Collections: deleted.Collections , Docs: deleted.Docs }
	if deleted.Done == false {
		reply.Collections = []string{}
		return
	}
	// The access keys for a folder that is gone go with it, so one can never
	// reach a later folder that reuses the id.
	revoked , err := models.RevokeScopedKeys( handlers.store( c ) , docOwner( c ) , deleted.Collections )
	for _ , key_id := range revoked {
		handlers.audit( c , logs.KindAdmin , "api key revoked: its collection was deleted" , fiber.Map{ "key_id": key_id , "collection": id } )
	}
	if err != nil { reply = nil }
	return
}

type rotateRequest struct {
	collectionPath
	Locks map[ string ]string `json:"locks" jsonschema_description:"Collection id to the lockbox of its new keys (1-2048 bytes each, at most 500 per call; see README.md, Lockboxes). The first call must carry the collection's own; each other's parent must have its new lockbox already, or in the same call. Sending one again for a collection replaces the one it had." error:"locks must map collection ids to lockboxes"`
}

type rotateReply struct {
	Started bool     `json:"started" jsonschema_description:"This call began the rotation."`
	Revoked []string `json:"revoked" jsonschema_description:"Access keys revoked because they reached a collection whose keys are changing (only on the call that began it). Share again once it is done."`
	Pending []string `json:"pending" jsonschema_description:"Collections in the subtree still without a new lockbox."`
}

// rotateMaxLocks caps the lockboxes one rotate call carries, so it stays
// well inside the body limit.
const rotateMaxLocks = 500

// rotateKeys stages new keys for a collection and every collection under
// it: the first step of a rotation (docstore/rotate.go, README.md "Rotating
// keys"). Starting one revokes every access key that reaches into the
// subtree: what they hold is the keys being replaced.
//
// @route("POST /api/collections/{collection}/rotate", summary="Start rotating a collection's keys",
//     tag="Documents", errors=(403, 404, 409),
//     description="Sets the lockboxes of new keys for the collection and the collections under it, parents first, "
//         "in as many calls as it takes. The first call, carrying the collection's own, starts the rotation and "
//         "revokes every access key scoped to a collection in the subtree, which stop working at once. Meanwhile collection envelopes written "
//         "there must be sealed with the new keys (409 stale_key otherwise), and collections there cannot be made, "
//         "moved or given lockboxes (409 rotating). Re-seal every document, then POST .../rotate/commit. 409 "
//         "rotating: a collection above or under it is already being rotated. A collection already staged takes "
//         "the new lockbox in place of its old one. 400 bad_lock: a lockbox that is not one, or is for another "
//         "parent. 409 rotate_parent_first. An access key cannot rotate (403). POST .../rotate/abort undoes it "
//         "before anything is resealed.",
// )
func ( handlers *Handlers ) rotateKeys( c fiber.Ctx , in *rotateRequest ) ( reply *rotateReply , err error ) {
	if refused := in.check(); refused != nil {
		err = refused
		return
	}
	if docScope( c ) != nil {
		err = refuse( fiber.StatusForbidden , "an access key cannot rotate keys" )
		return
	}
	if len( in.Locks ) > rotateMaxLocks {
		err = refuse( fiber.StatusBadRequest , "at most " + strconv.Itoa( rotateMaxLocks ) + " locks per call" )
		return
	}
	for id , lock := range in.Locks {
		if docstore.ValidCollection( id ) == false || lock == "" || len( lock ) > docstore.LockMaxBytes {
			err = refuse( fiber.StatusBadRequest , "locks must map collection ids to lockboxes of 1-" + strconv.Itoa( docstore.LockMaxBytes ) + " bytes" )
			return
		}
	}
	owner := docOwner( c )
	rotation , stage_err := handlers.docs( c ).StageRotation( owner , in.Collection , in.Locks )
	if stage_err != nil {
		err = handlers.docRefusal( stage_err )
		return
	}
	handlers.docsChanged( c , foldersChanged )
	reply = &rotateReply{ Started: rotation.Started , Revoked: []string{} , Pending: rotation.Pending }
	if rotation.Started {
		handlers.audit( c , logs.KindAdmin , "collection keys rotation started" , fiber.Map{ "collection": in.Collection , "collections": len( rotation.Subtree ) } )
		revoked , revoke_err := models.RevokeScopedKeys( handlers.store( c ) , owner , rotation.Subtree )
		for _ , key_id := range revoked {
			handlers.audit( c , logs.KindAdmin , "api key revoked: its collection's keys are being rotated" , fiber.Map{ "key_id": key_id , "collection": in.Collection } )
		}
		if revoke_err != nil {
			err = revoke_err
			return
		}
		reply.Revoked = append( reply.Revoked , revoked... )
	}
	return
}

type commitRotationReply struct {
	Collections []string `json:"collections" jsonschema_description:"Every collection now on its new keys, parents first."`
}

// commitRotation ends a rotation: every new lockbox becomes the
// collection's lockbox, in one step.
//
// @route("POST /api/collections/{collection}/rotate/commit", summary="Finish rotating a collection's keys",
//     tag="Documents", errors=(403, 404, 409),
//     description="Once every collection in the subtree has its new lockbox and every collection envelope in them "
//         "is sealed with the new keys, the new lockboxes replace the old ones, all at once. 409 rotate_incomplete "
//         "(with collections and docs: how many are left). 409 not_rotating: no rotation of this collection is "
//         "under way. 409 rotating: it is inside one; commit that one's collection.",
// )
func ( handlers *Handlers ) commitRotation( c fiber.Ctx , in *collectionPath ) ( reply *commitRotationReply , err error ) {
	if refused := in.check(); refused != nil {
		err = refused
		return
	}
	if docScope( c ) != nil {
		err = refuse( fiber.StatusForbidden , "an access key cannot rotate keys" )
		return
	}
	ids , commit_err := handlers.docs( c ).CommitRotation( docOwner( c ) , in.Collection )
	if commit_err != nil {
		err = handlers.docRefusal( commit_err )
		return
	}
	handlers.docsChanged( c , foldersChanged )
	handlers.audit( c , logs.KindAdmin , "collection keys rotated" , fiber.Map{ "collection": in.Collection , "collections": len( ids ) } )
	// The start already cut these keys off (each folder was born again);
	// revoking any left over, a second time, keeps the keys list true.
	revoked , revoke_err := models.RevokeScopedKeys( handlers.store( c ) , docOwner( c ) , ids )
	for _ , key_id := range revoked {
		handlers.audit( c , logs.KindAdmin , "api key revoked: its collection's keys were rotated" , fiber.Map{ "key_id": key_id , "collection": in.Collection } )
	}
	if revoke_err != nil {
		err = revoke_err
		return
	}
	reply = &commitRotationReply{ Collections: ids }
	return
}

type abortRotationReply struct {
	Collections []string `json:"collections" jsonschema_description:"Every collection back on only its old keys, parents first."`
}

// abortRotation calls off a rotation nothing has been resealed under yet:
// every new lockbox in the subtree goes, and the old keys stay.
//
// @route("POST /api/collections/{collection}/rotate/abort", summary="Call off rotating a collection's keys",
//     tag="Documents", errors=(403, 404, 409),
//     description="Drops every new lockbox in the subtree, so the collections keep the keys they had. 409 "
//         "rotate_resealed: a collection envelope there is already sealed with the new keys and would no longer "
//         "open; finish the rotation instead. 409 not_rotating, and 409 rotating when it is inside another "
//         "collection's rotation. Access keys revoked when it started stay revoked. An access key cannot (403).",
// )
func ( handlers *Handlers ) abortRotation( c fiber.Ctx , in *collectionPath ) ( reply *abortRotationReply , err error ) {
	if refused := in.check(); refused != nil {
		err = refused
		return
	}
	if docScope( c ) != nil {
		err = refuse( fiber.StatusForbidden , "an access key cannot rotate keys" )
		return
	}
	ids , abort_err := handlers.docs( c ).AbortRotation( docOwner( c ) , in.Collection )
	if abort_err != nil {
		err = handlers.docRefusal( abort_err )
		return
	}
	handlers.docsChanged( c , foldersChanged )
	handlers.audit( c , logs.KindAdmin , "collection keys rotation called off" , fiber.Map{ "collection": in.Collection , "collections": len( ids ) } )
	reply = &abortRotationReply{ Collections: ids }
	return
}

type listDocsRequest struct {
	collectionPath
	Page
	IncludeBody string `json:"include_body,omitempty" query:"include_body" jsonschema:"enum=true" jsonschema_description:"Add each document's ciphertext. A page with bodies stops early at 8 MiB of them; follow next." error:"include_body must be true"`
}

type listDocsReply struct {
	Docs []docListRow `json:"docs"`
	Paged
}

// listBodyBytes caps the ciphertext one page of documents with bodies
// carries. Without it, limit=1000 of the largest documents is gigabytes in
// memory for one request, which even a read-only access key could ask for.
// A page that reaches it ends early, and next says where to carry on.
const listBodyBytes = 8 << 20

// listDocs is one page of a collection's documents, by id. ?include_body=true
// adds each one's ciphertext, so a client can fetch a collection in pages
// rather than one document at a time.
//
// A collection that does not exist is a 404, as GET /api/collections/{id}
// is: listing an id answers only for a folder the caller has.
//
// @route("GET /api/collections/{collection}/docs", summary="A collection's documents", tag="Documents",
//     errors=(404,),
//     description="Live documents by id. Deleted ones are left out; GET /api/changes reports them. "
//         "404 when there is no such collection.",
// )
func ( handlers *Handlers ) listDocs( c fiber.Ctx , in *listDocsRequest ) ( reply *listDocsReply , err error ) {
	refused := in.check()
	if refused == nil { refused = handlers.checkScope( c , in.Collection , false ) }
	if refused == nil {
		if _ , found_err := handlers.docs( c ).GetCollection( docOwner( c ) , in.Collection ); found_err != nil {
			refused = handlers.docRefusal( found_err )
		}
	}
	if refused != nil {
		err = refused
		return
	}
	with_bodies := in.IncludeBody == "true"
	docs , total , err := handlers.docs( c ).List( docOwner( c ) , in.Collection , in.Offset , pageLimit( in.Page ) , with_bodies , listBodyBytes )
	if err != nil { return }
	rows := make( []docListRow , 0 , len( docs ) )
	for _ , doc := range docs {
		row := docListRow{ docMeta: newDocMeta( doc ) }
		if with_bodies { row.Body = base64.StdEncoding.EncodeToString( doc.Body ) }
		rows = append( rows , row )
	}
	reply = &listDocsReply{ Docs: rows , Paged: pagedOf( in.Page , len( rows ) , total ) }
	return
}

// getDoc is one document with its ciphertext.
//
// @route("GET /api/collections/{collection}/docs/{doc_id}", summary="One document", tag="Documents",
//     errors=(404,),
// )
func ( handlers *Handlers ) getDoc( c fiber.Ctx , in *docPath ) ( reply *docWithBody , err error ) {
	refused := in.check()
	if refused == nil { refused = handlers.checkScope( c , in.Collection , false ) }
	if refused != nil {
		err = refused
		return
	}
	doc , get_err := handlers.docs( c ).Get( docOwner( c ) , in.Collection , in.DocID )
	if get_err != nil {
		err = handlers.docRefusal( get_err )
		return
	}
	reply = &docWithBody{ docMeta: newDocMeta( doc ) , Body: base64.StdEncoding.EncodeToString( doc.Body ) }
	return
}

type setDocRequest struct {
	docPath
	Body      string `json:"body" jsonschema_description:"Standard base64 (with padding) of the client's envelope. A collection envelope (what clients write): 0x02, the collection key's 16-byte id, a 24-byte nonce, XChaCha20-Poly1305 ciphertext of the JSON document, then a 64-byte Ed25519 signature. A private envelope (sealed by the master key alone, so never shareable): 0x01, the master key's id, nonce and ciphertext the same way, no signature. See README.md. The server stores it and never opens it." error:"body must be a base64 private or collection envelope (see README.md); the server stores ciphertext only"`
	IfVersion *int64 `json:"if_version,omitempty" jsonschema:"minimum=0" jsonschema_description:"Write only if the document is at this version: 0 means only if there is no live document. Absent: unconditional. A mismatch is 409 version_conflict with current_version and live, unless the live document is byte for byte this body: then this is a write sent again, answered with repeated." error:"if_version must be 0 or more"`
}

// envelope decodes a write's body and checks it is one the server takes.
func envelope( encoded string ) ( body []byte , refused *refusal ) {
	body , err := base64.StdEncoding.DecodeString( encoded )
	if err != nil || docstore.ValidEnvelope( body ) == false {
		refused = refuse( fiber.StatusBadRequest , "body must be a base64 private or collection envelope (see README.md); the server stores ciphertext only" )
		return
	}
	return
}

// setDoc creates or replaces a document. if_version makes it conditional:
// 0 only if there is no live document, n only if the live one is at n.
//
// @route("POST /api/collections/{collection}/docs/{doc_id}", summary="Create or replace a document",
//     tag="Documents", errors=(409, 413),
//     description="Too big is 413 doc_too_large (with max_bytes), over your quota 413 quota_exceeded (with "
//         "quota_bytes). Safe to send again after a lost answer: with if_version and the same sealed body, it "
//         "answers 200 with repeated and writes nothing twice. Seal again only to change the document.",
// )
func ( handlers *Handlers ) setDoc( c fiber.Ctx , in *setDocRequest ) ( reply *docWritten , err error ) {
	refused := in.check()
	var body []byte
	if refused == nil { body , refused = envelope( in.Body ) }
	if refused == nil { refused = handlers.checkScope( c , in.Collection , true ) }
	if refused == nil && docScope( c ) != nil && body[ 0 ] != docstore.EnvelopeCollection {
		refused = refuse( fiber.StatusBadRequest , "a scoped key writes collection envelopes only" )
	}
	if refused != nil {
		err = refused
		return
	}
	limits := handlers.docLimitsFor( c )
	doc , set_err := handlers.docs( c ).Set( docOwner( c ) , in.Collection , in.DocID , body , in.IfVersion , limits )
	if set_err != nil {
		err = handlers.docRefusal( set_err )
		return
	}
	handlers.docsChanged( c , docsWritten )
	reply = &docWritten{ docMeta: newDocMeta( doc ) , Repeated: doc.Repeated }
	return
}

type deleteDocRequest struct {
	docPath
	IfVersion *int64 `json:"if_version,omitempty" jsonschema:"minimum=1" jsonschema_description:"Delete only if the document is at this version. Absent: unconditional. If a delete of exactly that version already happened, this is one sent again, answered with repeated." error:"if_version must be 1 or more"`
}

// deleteDoc deletes a document, leaving a tombstone syncing clients see.
// Writing it again with if_version 0 brings it back, which is the undo.
//
// @route("POST /api/collections/{collection}/docs/{doc_id}/delete", summary="Delete a document",
//     tag="Documents", errors=(404, 409),
//     description="Leaves a tombstone that GET /api/changes reports for docs.tombstone_days. Writing the "
//         "document again with if_version 0 brings it back. Safe to send again after a lost answer when it has "
//         "if_version: the delete that already happened answers 200 with repeated, until its tombstone is "
//         "purged. Without if_version a second delete is 404.",
// )
func ( handlers *Handlers ) deleteDoc( c fiber.Ctx , in *deleteDocRequest ) ( reply *docDeleted , err error ) {
	refused := in.check()
	if refused == nil { refused = handlers.checkScope( c , in.Collection , true ) }
	if refused != nil {
		err = refused
		return
	}
	doc , delete_err := handlers.docs( c ).Delete( docOwner( c ) , in.Collection , in.DocID , in.IfVersion , handlers.docLimitsFor( c ).Scope )
	if delete_err != nil {
		err = handlers.docRefusal( delete_err )
		return
	}
	handlers.docsChanged( c , docsWritten )
	reply = &docDeleted{ docChange: newDocChange( doc , true ) , Repeated: doc.Repeated }
	return
}

type moveDocRequest struct {
	docPath
	ToCollection string `json:"to_collection" jsonschema:"minLength=1,maxLength=64" jsonschema_description:"The destination collection's id. It must exist." error:"to_collection must be 1-64 of A-Z a-z 0-9 _ -"`
	ToID         string `json:"to_id,omitempty" jsonschema:"maxLength=128" jsonschema_description:"The document's id there. Default: the same id." error:"to_id must be 1-128 of A-Z a-z 0-9 _ -"`
	Body         string `json:"body" jsonschema_description:"Standard base64 of the document's private or collection envelope, sealed for to_collection and to_id. See README.md." error:"body must be a base64 private or collection envelope (see README.md); the server stores ciphertext only"`
	IfVersion    *int64 `json:"if_version,omitempty" jsonschema:"minimum=1" jsonschema_description:"Move only if the source is at this version." error:"if_version must be 1 or more"`
}

type moveDocReply struct {
	Doc     docMeta   `json:"doc" jsonschema_description:"The document in its new place."`
	Deleted docChange `json:"deleted" jsonschema_description:"The tombstone left where it was."`
}

// moveDoc moves a document to another folder (or id) in one step. The body
// is the document sealed again by the client for its new place, since the
// old ciphertext is bound to the old one. if_version is the source's.
//
// @route("POST /api/collections/{collection}/docs/{doc_id}/move", summary="Move a document to another collection",
//     tag="Documents", errors=(404, 409, 413),
//     description="In one step: the document is written at to_collection/to_id and the old one becomes a "
//         "tombstone. A document's ciphertext is bound to its collection and id, so the client opens it and "
//         "seals it again for the new place, and sends that as body. 409 version_conflict: the source is not at "
//         "if_version, or a live document is already at the destination. 404: no such document, or no such "
//         "destination collection.",
// )
func ( handlers *Handlers ) moveDoc( c fiber.Ctx , in *moveDocRequest ) ( reply *moveDocReply , err error ) {
	to_id := in.ToID
	if to_id == "" { to_id = in.DocID }
	refused := in.check()
	if refused == nil && docstore.ValidCollection( in.ToCollection ) == false {
		refused = refuse( fiber.StatusBadRequest , "to_collection must be 1-64 of A-Z a-z 0-9 _ -" )
	}
	if refused == nil && docstore.ValidDocID( to_id ) == false {
		refused = refuse( fiber.StatusBadRequest , "to_id must be 1-128 of A-Z a-z 0-9 _ -" )
	}
	var body []byte
	if refused == nil { body , refused = envelope( in.Body ) }
	for _ , place := range []string{ in.Collection , in.ToCollection } {
		if refused == nil { refused = handlers.checkScope( c , place , true ) }
	}
	if refused == nil && docScope( c ) != nil && body[ 0 ] != docstore.EnvelopeCollection {
		refused = refuse( fiber.StatusBadRequest , "a scoped key writes collection envelopes only" )
	}
	if refused != nil {
		err = refused
		return
	}
	moved , gone , move_err := handlers.docs( c ).MoveDoc( docOwner( c ) , in.Collection , in.DocID , in.ToCollection , to_id , body , in.IfVersion , handlers.docLimitsFor( c ) )
	if move_err != nil {
		err = handlers.docRefusal( move_err )
		return
	}
	handlers.docsChanged( c , docsWritten )
	reply = &moveDocReply{ Doc: newDocMeta( moved ) , Deleted: newDocChange( gone , true ) }
	return
}

// maxBatch is the most writes and deletes one batch carries.
const maxBatch = 100

// batchOp is one write or delete in a batch. Its ids and body are checked by
// the handler, so a bad one is refused by itself and not the whole batch.
type batchOp struct {
	Op         string `json:"op" jsonschema:"enum=set,enum=delete"`
	Collection string `json:"collection" jsonschema_description:"The collection's id: 1-64 of A-Z a-z 0-9 _ -"`
	ID         string `json:"id" jsonschema_description:"The document's id: 1-128 of A-Z a-z 0-9 _ - (no dots)."`
	Body       string `json:"body,omitempty" jsonschema_description:"For a set: standard base64 (with padding) of the client's envelope (see Doc)."`
	IfVersion  *int64 `json:"if_version,omitempty" jsonschema:"minimum=0" jsonschema_description:"As on the single routes: for a set, 0 means only if there is no live document; for a delete, 1 or more. Send it, or a repeated send cannot be told from a new one."`
}

func ( batchOp ) APIName() ( name string ) { name = "BatchOp"; return }

// UnmarshalJSON refuses a field it does not know, as the request itself does:
// an if_version spelled wrong would otherwise be a write with no condition.
func ( op *batchOp ) UnmarshalJSON( raw []byte ) ( err error ) {
	type plain batchOp
	decoder := json.NewDecoder( bytes.NewReader( raw ) )
	decoder.DisallowUnknownFields()
	err = decoder.Decode( ( *plain )( op ) )
	return
}

type batchRequest struct {
	Atomic bool      `json:"atomic,omitempty" jsonschema_description:"All or nothing: one refusal and none of them is applied (409 batch_refused). Default false: each stands alone."`
	IfFeed string    `json:"if_feed,omitempty" jsonschema:"maxLength=64" jsonschema_description:"The feed from GET /api/changes these were made against. 409 feed_changed, with nothing applied, when the account's is another one now: its versions went back, so an old if_version could match by accident."`
	Ops    []batchOp `json:"ops" jsonschema:"minItems=1,maxItems=100" jsonschema_description:"Run in order. Each document at most once." error:"ops must be 1-100 writes and deletes"`
}

// batchResult is what became of one op: Doc when it applied, otherwise the
// error and the fields the single route would have sent with it.
type batchResult struct {
	Status         int        `json:"status" jsonschema_description:"What the single route would have answered: 200, 400, 404, 409 or 413. 424 not_applied: fine by itself, but atomic was set and another op was refused."`
	Collection     string     `json:"collection"`
	ID             string     `json:"id"`
	Doc            *docChange `json:"doc,omitempty" jsonschema_description:"On 200: the document as it is now, or its tombstone."`
	Repeated       bool       `json:"repeated,omitempty" jsonschema_description:"This exact write or delete was already here from an earlier send."`
	Error          string     `json:"error,omitempty" jsonschema_description:"version_conflict, stale_key, rotating, doc_too_large, quota_exceeded, share_quota_exceeded, no such document, no such collection, not_applied, and so on."`
	CurrentVersion *int64     `json:"current_version,omitempty" jsonschema_description:"With version_conflict; 0 when there is no live document."`
	Live           *bool      `json:"live,omitempty" jsonschema_description:"With version_conflict: there is a live document."`
	MaxBytes       *int       `json:"max_bytes,omitempty" jsonschema_description:"With doc_too_large."`
	QuotaBytes     *int64     `json:"quota_bytes,omitempty" jsonschema_description:"With quota_exceeded and share_quota_exceeded."`
	MaxCollections *int       `json:"max_collections,omitempty" jsonschema_description:"With too_many_collections."`
}

func ( batchResult ) APIName() ( name string ) { name = "BatchResult"; return }

type batchReply struct {
	Results []batchResult `json:"results" jsonschema_description:"One for each op, in the same order."`
}

// extraOf is one of a refusal's extra fields, nil when it has none by name.
func extraOf[ T any ]( refused *refusal , name string ) ( value *T ) {
	if held , ok := refused.extra[ name ].( T ); ok { value = &held }
	return
}

// batchResultOf is one op's result as the API shows it.
func ( handlers *Handlers ) batchResultOf( op batchOp , result docstore.OpResult , applied bool ) ( row batchResult , err error ) {
	row = batchResult{ Collection: op.Collection , ID: op.ID }
	if result.Err != nil {
		var refused *refusal
		if errors.As( result.Err , &refused ) == false { refused = handlers.docRefusal( result.Err ) }
		if refused.status >= 500 { return row , refused }
		row.Status , row.Error = refused.status , refused.message
		row.CurrentVersion = extraOf[ int64 ]( refused , "current_version" )
		row.Live = extraOf[ bool ]( refused , "live" )
		row.MaxBytes = extraOf[ int ]( refused , "max_bytes" )
		row.QuotaBytes = extraOf[ int64 ]( refused , "quota_bytes" )
		row.MaxCollections = extraOf[ int ]( refused , "max_collections" )
		return
	}
	row.Repeated = result.Doc.Repeated
	// What an earlier send already did stays done, applied or not.
	if applied == false && row.Repeated == false {
		row.Status , row.Error = fiber.StatusFailedDependency , "not_applied"
		return
	}
	change := newDocChange( result.Doc , result.Doc.Deleted )
	row.Status , row.Doc = fiber.StatusOK , &change
	return
}

// storeOp checks one op the way its single route checks a request. What is
// wrong with it is its own refusal, not the batch's.
func storeOp( op batchOp , scoped bool ) ( checked docstore.Op ) {
	checked = docstore.Op{ Delete: op.Op == "delete" , Collection: op.Collection , ID: op.ID , IfVersion: op.IfVersion }
	refused := docPath{ collectionPath: collectionPath{ Collection: op.Collection } , DocID: op.ID }.check()
	switch {
	case refused != nil:
	case checked.Delete && op.Body != "":
		refused = refuse( fiber.StatusBadRequest , "a delete takes no body" )
	case checked.Delete && op.IfVersion != nil && *op.IfVersion < 1:
		refused = refuse( fiber.StatusBadRequest , "if_version must be 1 or more" )
	case checked.Delete == false:
		checked.Body , refused = envelope( op.Body )
		if refused == nil && scoped && checked.Body[ 0 ] != docstore.EnvelopeCollection {
			refused = refuse( fiber.StatusBadRequest , "a scoped key writes collection envelopes only" )
		}
	}
	if refused != nil { checked.Refused = refused }
	return
}

// batchDocs is many writes and deletes in one request and one transaction.
// A scoped key's folder and its write access are checked here once, and
// every op's collection again inside the transaction (docstore.Batch).
//
// @route("POST /api/docs/batch", summary="Write and delete many documents", tag="Documents", errors=(404, 409, 413),
//     description="Up to 100 writes and deletes, run in order in one transaction, each with its own if_version. "
//         "200 carries one result for each op, in order: look at every status, since some may be refused "
//         "while the rest applied. With atomic, 200 means all of them applied; otherwise 409 batch_refused "
//         "carries the same results and nothing was written. Safe to send again as it was after a lost answer: "
//         "what already landed answers 200 with repeated. The same document twice in one batch is 400. Each "
//         "document may be up to max_doc_bytes and the whole request up to max_body_bytes (both in GET "
//         "/api/collections); a longer request is 413 with nothing applied.",
// )
func ( handlers *Handlers ) batchDocs( c fiber.Ctx , in *batchRequest ) ( reply *batchReply , err error ) {
	type place struct { collection , id string }
	seen := map[ place ]bool{}
	ops := make( []docstore.Op , 0 , len( in.Ops ) )
	scope := docScope( c )
	for _ , op := range in.Ops {
		at := place{ op.Collection , op.ID }
		if seen[ at ] {
			err = refuse( fiber.StatusBadRequest , "ops has the same document twice" )
			return
		}
		seen[ at ] = true
		ops = append( ops , storeOp( op , scope != nil ) )
	}
	if scope != nil {
		if refused := handlers.checkScope( c , scope.Collection , true ); refused != nil {
			err = refused
			return
		}
	}
	results , applied , batch_err := handlers.docs( c ).Batch( docOwner( c ) , ops , in.IfFeed , in.Atomic , handlers.docLimitsFor( c ) )
	if batch_err != nil {
		err = handlers.docRefusal( batch_err )
		return
	}
	handlers.docsChanged( c , docsWritten )
	rows := make( []batchResult , len( results ) )
	for index , result := range results {
		if rows[ index ] , err = handlers.batchResultOf( in.Ops[ index ] , result , applied ); err != nil { return }
	}
	if applied == false {
		err = refuse( fiber.StatusConflict , "batch_refused" , fiber.Map{ "results": rows } )
		return
	}
	reply = &batchReply{ Results: rows }
	return
}

type listChangesRequest struct {
	Since       int64  `json:"since,omitempty" query:"since" jsonschema:"minimum=0" jsonschema_description:"The next_since of your last call. Default 0: everything." error:"since must be 0 or more"`
	Limit       int    `json:"limit,omitempty" query:"limit" jsonschema:"minimum=1,maximum=1000,default=200" jsonschema_description:"Changes to return. Default 200." error:"limit must be 1-1000"`
	IncludeBody string `json:"include_body,omitempty" query:"include_body" jsonschema:"enum=true" jsonschema_description:"Add each live document's ciphertext, except a file part's (an id starting _file_; see README.md, Files). A page with bodies stops early at 8 MiB of them; more then says so." error:"include_body must be true"`
}

type listChangesReply struct {
	Feed      string       `json:"feed" jsonschema_description:"Names this run of change numbers. Save it with next_since. If it is ever a different one, a backup was restored or the account was imported here: forget next_since and start again from 0, keeping any writes you have not sent yet."`
	Changes   []docFeedRow `json:"changes"`
	NextSince int64        `json:"next_since" jsonschema_description:"Pass as since next time."`
	More      bool         `json:"more" jsonschema_description:"Another page is waiting."`
}

// listChanges is the sync feed: everything in the caller's account that
// changed after ?since=, oldest first, deletes included.
// ?include_body=true adds each live document's ciphertext, so one request
// brings many documents. Keep calling with next_since while more is true.
//
// @route("GET /api/changes", summary="What changed since you last synced", tag="Documents", errors=(404, 410),
//     description="Every write and delete in your account after change number since, oldest first; an access "
//         "key sees its own folder and those under it. Start from 0, keep calling with next_since while more "
//         "is true, and save feed and next_since for next time. Start again from 0 when feed is not the one "
//         "you saved, and on 410 sync_expired: deletes you never saw have been purged, or the account's "
//         "change numbers are behind yours.",
// )
func ( handlers *Handlers ) listChanges( c fiber.Ctx , in *listChangesRequest ) ( reply *listChangesReply , err error ) {
	query := docstore.ChangesQuery{ Since: in.Since , Limit: in.Limit , Bodies: in.IncludeBody == "true" , MaxBytes: listBodyBytes }
	if query.Limit == 0 { query.Limit = pageDefault }
	if scope := docScope( c ); scope != nil {
		if refused := handlers.checkScopeRoot( c ); refused != nil {
			err = refused
			return
		}
		query.Root = scope.Collection
	}
	page , changes_err := handlers.docs( c ).Changes( docOwner( c ) , query )
	if changes_err != nil {
		err = handlers.docRefusal( changes_err )
		return
	}
	reply = &listChangesReply{ Feed: page.Feed , Changes: make( []docFeedRow , 0 , len( page.Docs ) ) , NextSince: in.Since , More: page.More }
	for _ , doc := range page.Docs {
		row := docFeedRow{ docChange: newDocChange( doc , doc.Deleted ) }
		if len( doc.Body ) > 0 { row.Body = base64.StdEncoding.EncodeToString( doc.Body ) }
		reply.Changes = append( reply.Changes , row )
		reply.NextSince = doc.Seq
	}
	return
}

type keyringReply struct {
	Keyring   string    `json:"keyring" jsonschema_description:"JSON text; see README.md, Keyring."`
	Version   int64     `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
}

// getKeyring is the caller's wrapped master key, for unlocking with a
// passphrase. It is useless without the passphrase; see README.md. Only a
// browser session reaches it: an API key that was never given the master key
// must not be able to take the keyring away and guess the passphrase offline,
// and services hold the raw key instead.
//
// @route("GET /api/keyring", summary="Your wrapped master key", tag="Documents", errors=(403,404,), access=SESSION_ONLY,
//     description="The master key sealed under a key derived from your passphrase (Argon2id), stored as the "
//         "client wrote it. Useless without the passphrase. 404 when no passphrase has been set. 403 "
//         "key_made_session for a browser that signed in through a link an API key made, directly or not; 403 "
//         "view_only for one looking through a view link.",
// )
func ( handlers *Handlers ) getKeyring( c fiber.Ctx , in *apidoc.None ) ( reply *keyringReply , err error ) {
	if refused := keyringSession( c ); refused != nil {
		err = refused
		return
	}
	keyring , err := handlers.docs( c ).GetKeyring( docOwner( c ) )
	if errors.Is( err , docstore.ErrNotFound ) {
		err = refuse( fiber.StatusNotFound , "no keyring" )
		return
	}
	if err != nil { return }
	// Every read is on the account's log, with who issued the link this
	// browser signed in through when that was someone else (an admin can
	// sign in as anyone below them): the keyring is what a passphrase is
	// guessed against.
	detail := fiber.Map{}
	if session := security.ActorFrom( c ).Session; session != nil && session.IssuedBy != 0 { detail[ "issued_by" ] = session.IssuedBy }
	handlers.audit( c , logs.KindAuth , "keyring read" , detail )
	reply = &keyringReply{ Keyring: keyring.Body , Version: keyring.Version , UpdatedAt: keyring.UpdatedAt }
	return
}

// keyringSession refuses a browser whose way in started with an API key: it
// signed in through a login link a key made, or one a session made that
// did (models.Session.MintedByKey). A key may make accounts and, through
// them, links; the keyring is kept from all of it, as from the key itself,
// so a key that was never given the master key cannot take the keyring away
// to guess the passphrase, or replace it. Such a browser still opens
// documents with the raw master key. A link from a person (or a shell) gives
// a browser that reaches it.
//
// A browser looking through a view link gets 403 view_only: the link shows
// the account to whoever holds it, and the keyring is what a passphrase is
// guessed against offline.
func keyringSession( c fiber.Ctx ) ( refused *refusal ) {
	actor := security.ActorFrom( c )
	if actor.Viewing() {
		refused = &refusal{ status: fiber.StatusForbidden , message: "view_only" , code: apidoc.CodeViewOnly }
		return
	}
	if session := actor.Session; session != nil && session.MintedByKey != "" {
		refused = refuse( fiber.StatusForbidden , "key_made_session" )
	}
	return
}

type setKeyringRequest struct {
	Keyring   string `json:"keyring" jsonschema:"minLength=1,maxLength=4096" jsonschema_description:"JSON text; see README.md, Keyring." error:"keyring must be 1-4096 bytes"`
	IfVersion *int64 `json:"if_version,omitempty" jsonschema:"minimum=0" jsonschema_description:"0: only if none is set yet. n: only if the stored one is at n." error:"if_version must be 0 or more"`
}

type setKeyringReply struct {
	Version   int64     `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
}

// setKeyring stores a new wrapped master key: a passphrase set or changed.
// Browser sessions only, like getKeyring, so an API key cannot replace it
// and lock the owner's passphrase out.
//
// @route("POST /api/keyring", summary="Set or change your passphrase", tag="Documents", errors=(403,409,), access=SESSION_ONLY,
//     description="Stores a new wrapped master key. Documents are not re-encrypted: they stay under the same "
//         "master key.",
// )
func ( handlers *Handlers ) setKeyring( c fiber.Ctx , in *setKeyringRequest ) ( reply *setKeyringReply , err error ) {
	if refused := keyringSession( c ); refused != nil {
		err = refused
		return
	}
	keyring , set_err := handlers.docs( c ).SetKeyring( docOwner( c ) , in.Keyring , in.IfVersion )
	if errors.Is( set_err , docstore.ErrTooLarge ) {
		err = refuse( fiber.StatusBadRequest , "keyring must be 1-" + strconv.Itoa( docstore.KeyringMaxBytes ) + " bytes" )
		return
	}
	if set_err != nil {
		err = handlers.docRefusal( set_err )
		return
	}
	handlers.audit( c , logs.KindAuth , "keyring set" , fiber.Map{ "version": keyring.Version } )
	reply = &setKeyringReply{ Version: keyring.Version , UpdatedAt: keyring.UpdatedAt }
	return
}
