package routes

import (
	base64 "encoding/base64"
	json "encoding/json"
	strconv "strconv"
	strings "strings"
	sync "sync"
	atomic "sync/atomic"
	time "time"

	fiber "github.com/gofiber/fiber/v3"

	apidoc "github.com/8529398670/E2EEDB/server/apidoc"
	docstore "github.com/8529398670/E2EEDB/server/docstore"
	models "github.com/8529398670/E2EEDB/server/models"
	security "github.com/8529398670/E2EEDB/server/security"
	stream "github.com/8529398670/E2EEDB/server/stream"
)

// What a syncing client needs beside the documents themselves: what its key
// may do, many documents by name, and to hear when there is something new.

type docAccessReply struct {
	Collection    string     `json:"collection" jsonschema_description:"The collection an access key is for: it reaches that one and those under it. \"\" for the whole account."`
	Write         bool       `json:"write" jsonschema_description:"Whether it may write and delete documents."`
	ExpiresAt     *time.Time `json:"expires_at,omitempty" jsonschema_description:"When the API key stops working; absent for one that does not expire, and for a browser session."`
	UsedBytes     int64      `json:"used_bytes" jsonschema_description:"What counts against quota_bytes; for an access key, in its own collections."`
	DocCount      int        `json:"doc_count"`
	QuotaBytes    int64      `json:"quota_bytes" jsonschema_description:"0: no quota. For an access key, what its shared folder may hold."`
	MaxDocBytes   int        `json:"max_doc_bytes" jsonschema_description:"Largest one document may be, in ciphertext bytes."`
	MaxBatch      int        `json:"max_batch" jsonschema_description:"Most documents in one POST /api/docs/batch or /api/docs/get."`
	MaxBodyBytes  int        `json:"max_body_bytes" jsonschema_description:"Largest one request may be, as sent: the whole JSON body, base64 included."`
	RateLimit     int        `json:"rate_limit" jsonschema_description:"Requests this key may make per window; for a browser session, its address's."`
	WindowSeconds int        `json:"window_seconds"`
}

// docAccess is what the caller may do with documents, in one request: so an
// app can tell a key that is read-only, nearly full or about to expire before
// it fails.
//
// @route("GET /api/docs/access", summary="What your key may do", tag="Documents", errors=(404,),
//     description="The collection it reaches, whether it may write, when it expires, what is used and left, and "
//         "the limits to split requests by.",
// )
func ( handlers *Handlers ) docAccess( c fiber.Ctx , in *apidoc.None ) ( reply *docAccessReply , err error ) {
	cfg := handlers.cfg()
	limits := handlers.docLimits()
	reply = &docAccessReply{
		Write: security.ActorFrom( c ).Role != models.RoleViewer,
		QuotaBytes: limits.QuotaBytes , MaxDocBytes: limits.MaxDocBytes , MaxBatch: maxBatch , MaxBodyBytes: cfg.BodyLimit,
		RateLimit: cfg.RateLimitMax , WindowSeconds: int( cfg.RateLimitWindow / time.Second ),
	}
	if key := security.APIKeyFrom( c ); key != nil {
		reply.ExpiresAt , reply.RateLimit = key.ExpiresAt , cfg.RateLimitKeyMax
	}
	scope := docScope( c )
	if scope == nil {
		usage , usage_err := handlers.docs( c ).Usage( docOwner( c ) )
		if usage_err != nil { return nil , usage_err }
		reply.UsedBytes , reply.DocCount = usage.Charged() , usage.Docs
		return
	}
	if refused := handlers.checkScopeRoot( c ); refused != nil { return nil , refused }
	reply.Collection , reply.Write , reply.QuotaBytes = scope.Collection , reply.Write && scope.Write , cfg.Docs.ShareQuotaBytes
	_ , _ , reply.UsedBytes , reply.DocCount , err = handlers.scopedCollections( c , docOwner( c ) , scope.Collection , 0 , 0 )
	if err != nil { reply = nil }
	return
}

// docRef names one document in a request.
type docRef struct {
	Collection string `json:"collection" jsonschema_description:"The collection's id: 1-64 of A-Z a-z 0-9 _ -"`
	ID         string `json:"id" jsonschema_description:"The document's id: 1-128 of A-Z a-z 0-9 _ - (no dots)."`
}

func ( docRef ) APIName() ( name string ) { name = "DocRef"; return }

type getDocsRequest struct {
	Docs []docRef `json:"docs" jsonschema:"minItems=1,maxItems=100" jsonschema_description:"The documents to read." error:"docs must name 1-100 documents"`
}

// foundDoc is one answer: the document, or only its name when there is none.
type foundDoc struct {
	Collection string       `json:"collection"`
	ID         string       `json:"id"`
	Doc        *docWithBody `json:"doc,omitempty" jsonschema_description:"Absent: there is no live document there, or it is outside your key's collection."`
}

func ( foundDoc ) APIName() ( name string ) { name = "FoundDoc"; return }

type getDocsReply struct {
	Docs []foundDoc `json:"docs" jsonschema_description:"One for each asked for, in the same order."`
	More bool       `json:"more" jsonschema_description:"The answer ended early, at 8 MiB of ciphertext: ask again for the ones after the last."`
}

// getDocs is many documents by name in one request.
//
// @route("POST /api/docs/get", summary="Read many documents", tag="Documents", errors=(404,),
//     description="Up to 100 documents by collection and id, with their ciphertext, as they were at one moment. "
//         "One that is not there has no doc. Only a read, for viewers too; it is a POST because the list is long.",
// )
func ( handlers *Handlers ) getDocs( c fiber.Ctx , in *getDocsRequest ) ( reply *getDocsReply , err error ) {
	places := make( []docstore.Place , 0 , len( in.Docs ) )
	for _ , ref := range in.Docs {
		if refused := ( docPath{ collectionPath: collectionPath{ Collection: ref.Collection } , DocID: ref.ID } ).check(); refused != nil { return nil , refused }
		places = append( places , docstore.Place{ Collection: ref.Collection , ID: ref.ID } )
	}
	if refused := handlers.checkScopeRoot( c ); refused != nil { return nil , refused }
	docs , found , err := handlers.docs( c ).GetMany( docOwner( c ) , places , handlers.docLimitsFor( c ).Scope , listBodyBytes )
	if err != nil { return }
	reply = &getDocsReply{ Docs: make( []foundDoc , 0 , len( docs ) ) , More: len( docs ) < len( places ) }
	for index , doc := range docs {
		row := foundDoc{ Collection: doc.Collection , ID: doc.ID }
		if found[ index ] { row.Doc = &docWithBody{ docMeta: newDocMeta( doc ) , Body: base64.StdEncoding.EncodeToString( doc.Body ) } }
		reply.Docs = append( reply.Docs , row )
	}
	return
}

// ---- live updates ----

// docStreamsPerAccount and docStreamsPerKey are how many streams may be open
// at once: one key is held to fewer, so someone a folder was shared with
// cannot take every place the account has.
const (
	docStreamsPerAccount = 256
	docStreamsPerKey     = 64
)

// What wakes the streams of an account.
const (
	docsWritten    = "docs"
	foldersChanged = "folders"
)

// docStreams is everyone listening for an account's document changes.
type docStreams struct {
	hubs *stream.Hubs
	lock sync.Mutex
	open map[ string ]int
}

func newDocStreams() ( streams *docStreams ) {
	streams = &docStreams{ hubs: stream.NewHubs( docStreamsPerAccount ) , open: map[ string ]int{} }
	return
}

// take counts one more stream for who, or answers false at the limit.
func ( streams *docStreams ) take( who string ) ( ok bool ) {
	streams.lock.Lock()
	defer streams.lock.Unlock()
	if streams.open[ who ] >= docStreamsPerKey { return }
	streams.open[ who ]++
	ok = true
	return
}

func ( streams *docStreams ) give( who string ) {
	streams.lock.Lock()
	defer streams.lock.Unlock()
	if streams.open[ who ]--; streams.open[ who ] <= 0 { delete( streams.open , who ) }
}

// docAccount is an account's name among the streams: ids are only unique
// inside an instance.
func docAccount( c fiber.Ctx ) ( name string ) {
	name = security.ScopeFrom( c ) + "/" + strconv.FormatUint( docOwner( c ) , 10 )
	return
}

// docsChanged wakes the account's streams after a write (docsWritten) or a
// change to its folders (foldersChanged). Each looks for itself whether
// anything it may see is new.
func ( handlers *Handlers ) docsChanged( c fiber.Ctx , what string ) {
	handlers.docStreams.hubs.Publish( docAccount( c ) , what , "1" )
}

// CloseStreams ends every document stream, for shutdown: one never finishes
// by itself.
func ( handlers *Handlers ) CloseStreams() { handlers.docStreams.hubs.Close() }

// streamDocs is the stream a syncing client keeps open instead of asking
// again and again. It says only that there is something to fetch, and an
// access key hears only about its own collections: each stream looks up the
// newest change its key can see, so a write elsewhere sends nothing.
//
// @route("GET /api/docs/stream", summary="Hear when documents change", tag="Documents",
//     reply_type="text/event-stream", errors=(404, 503),
//     description="Server-sent events. docs carries {\"feed\":F,\"seq\":N}: the feed, and the newest change "
//         "number you can see in it. It comes first when the stream opens, then after every write. Call GET "
//         "/api/changes when either is not what you have. folders means a collection was made, renamed, moved, deleted or given other keys: read GET "
//         "/api/collections again. The stream ends when the key stops working. With an API key, send it in the "
//         "Authorization header as always (fetch can; EventSource cannot). At most 64 at once for one key.",
// )
func ( handlers *Handlers ) streamDocs( c fiber.Ctx , in *apidoc.None ) ( err error ) {
	if refused := handlers.checkScopeRoot( c ); refused != nil { return refused }
	account , owner , scope := docAccount( c ) , docOwner( c ) , docScope( c )
	who := account
	if key := security.APIKeyFrom( c ); key != nil { who += "/" + key.ID }
	if handlers.docStreams.take( who ) == false {
		err = refuse( fiber.StatusServiceUnavailable , "too_many_streams" )
		return
	}
	// Copied now: they are read again after this request has ended.
	header := strings.Clone( c.Get( fiber.HeaderAuthorization ) )
	cookie := strings.Clone( c.Cookies( handlers.cfg().SessionCookieName() ) )

	var folders atomic.Bool
	folders.Store( true )
	accept := func( event string , _ string ) bool {
		if event == foldersChanged { folders.Store( true ) }
		return true
	}
	opened := false
	heard := ""
	var seen int64
	var mark uint64
	look := func() ( frames string , ok bool ) {
		store , key , user , release := handlers.Guard.Recheck( header , cookie )
		defer release()
		if user == nil || user.ID != owner { return }
		docs , docs_err := docstore.For( store )
		if docs_err != nil { return }
		root := ""
		if scope != nil {
			// The key as it is now, for the folder it was made for.
			if key == nil || key.Scope == nil || *key.Scope != *scope { return }
			entry , entry_err := docs.GetCollection( owner , scope.Collection )
			if entry_err != nil || entry.Born != scope.Born { return }
			root = scope.Collection
		}
		if folders.Swap( false ) {
			now , mark_err := docs.FolderMark( owner , root )
			if mark_err != nil { return }
			if opened && now != mark { frames += stream.Format( foldersChanged , "1" ) }
			mark = now
		}
		feed , feed_err := docs.Feed( owner )
		if feed_err != nil { return }
		// A backup was restored under the stream: the numbers went back.
		if feed != heard { opened , seen , heard = false , 0 , feed }
		newest , newest_err := docs.Newest( owner , root , seen )
		if newest_err != nil { return }
		if opened == false || newest > seen {
			seen , opened = newest , true
			data , _ := json.Marshal( fiber.Map{ "feed": feed , "seq": newest } )
			frames += stream.Format( docsWritten , string( data ) )
		}
		ok = true
		return
	}
	err = stream.ServeLook( c , handlers.docStreams.hubs.For( account ) , accept , look , func() { handlers.docStreams.give( who ) } )
	return
}
