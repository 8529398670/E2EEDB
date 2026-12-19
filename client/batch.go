package client

import (
	context "context"
	json "encoding/json"
	errors "errors"
	http "net/http"
	strconv "strconv"
	strings "strings"
)

// Syncing many documents: ChangedDocs brings what changed with the documents
// decrypted, and Batch sends many writes and deletes at once.
//
// An Op is sealed when it is made and never again, so a program can keep it
// (as JSON) until the server has answered and send that same one after a lost
// answer: the server knows it for the same write and answers Repeated.

// ErrBatchRefused: an all-or-nothing batch with at least one op refused.
// Nothing was applied, and the results say what each op ran into.
var ErrBatchRefused = errors.New( "e2eedb: batch refused, nothing was applied" )

// ErrNotApplied is the result of an op that was fine by itself in a batch
// that was refused.
var ErrNotApplied = errors.New( "e2eedb: not applied, another op in the batch was refused" )

// MaxBatch is the most ops one Batch may carry.
const MaxBatch = 100

// ChangedDoc is one change with its document. Data is nil for a delete, and
// when Err is set: this document could not be opened (ErrWrongKey,
// ErrCorrupt), which does not stop the others. It is also nil for a part of an
// attachment (PutFile), which the feed only names: GetFile fetches those.
type ChangedDoc struct {
	Meta
	Data json.RawMessage
	Err  error
}

// ChangedDocsPage is one page of ChangedDocs; see Changes for its fields.
type ChangedDocsPage struct {
	Feed      string
	Docs      []ChangedDoc
	NextSince int64
	More      bool
}

// ChangedDocs is Changes with each live document decrypted. A page may hold
// fewer than limit when the documents are big; More still says whether
// another is waiting. An error fetching a collection's keys (no network, say)
// is returned, not put on the document, so a sync never moves past it.
func ( client *Client ) ChangedDocs( ctx context.Context , since int64 , limit int ) ( page ChangedDocsPage , err error ) {
	var reply struct {
		Feed    string `json:"feed"`
		Changes []struct {
			Meta
			Body string `json:"body"`
		} `json:"changes"`
		NextSince int64 `json:"next_since"`
		More      bool  `json:"more"`
	}
	path := "/api/changes?include_body=true&since=" + strconv.FormatInt( since , 10 ) + "&limit=" + strconv.Itoa( limit )
	if err = client.call( ctx , http.MethodGet , path , nil , &reply ); err != nil { return }
	docs := make( []ChangedDoc , 0 , len( reply.Changes ) )
	for _ , row := range reply.Changes {
		doc := ChangedDoc{ Meta: row.Meta }
		if row.Deleted == false && strings.HasPrefix( row.ID , filePartPrefix ) == false {
			doc.Err = client.open( ctx , row.Collection , row.ID , row.Meta , row.Body , &doc.Data )
			if doc.Err != nil {
				if errors.Is( doc.Err , ErrWrongKey ) == false && errors.Is( doc.Err , ErrCorrupt ) == false { return page , doc.Err }
				doc.Data = nil
			}
		}
		docs = append( docs , doc )
	}
	page = ChangedDocsPage{ Feed: reply.Feed , Docs: docs , NextSince: reply.NextSince , More: reply.More }
	return
}

// Op is one write or delete for Batch, ready to send: a write's Body is
// already sealed. Its JSON is what the server takes, and what to keep it as.
type Op struct {
	Op         string `json:"op"`
	Collection string `json:"collection"`
	ID         string `json:"id"`
	Body       string `json:"body,omitempty"`
	IfVersion  *int64 `json:"if_version,omitempty"`
}

// SetOp seals value for collection/id, for Batch. Give it IfVersion or
// MustNotExist: only then can the server tell a second send from a new write.
func ( client *Client ) SetOp( ctx context.Context , collection string , id string , value any , options ...WriteOption ) ( op Op , err error ) {
	plaintext , err := json.Marshal( value )
	if err != nil { return }
	key , err := client.writeKey( ctx , collection , options )
	if err != nil { return }
	envelope , err := key.Seal( id , plaintext )
	if err != nil { return }
	op = Op{ Op: "set" , Collection: collection , ID: id , Body: b64.EncodeToString( envelope ) , IfVersion: writeOpts( options ).ifVersion }
	return
}

// DeleteOp is a delete of collection/id, for Batch. Give it IfVersion, for
// the same reason as SetOp.
func DeleteOp( collection string , id string , options ...WriteOption ) ( op Op ) {
	op = Op{ Op: "delete" , Collection: collection , ID: id , IfVersion: writeOpts( options ).ifVersion }
	return
}

// OpResult is what became of one Op. Err is nil when it applied, and
// otherwise what Set or Delete would have answered: a *ConflictError,
// ErrStaleKey (forget this Op and make a new one with SetOp), and so on.
type OpResult struct {
	Meta
	Err error
}

// BatchOption changes how Batch applies its ops.
type BatchOption func( request map[ string ]any )

// AllOrNothing applies every op or none: one refusal and the batch is
// ErrBatchRefused.
func AllOrNothing() BatchOption {
	return func( request map[ string ]any ) { request[ "atomic" ] = true }
}

// IfFeed applies the batch only while the account's feed is still the one the
// caller synced from (Changes.Feed); otherwise it is ErrFeedChanged.
func IfFeed( feed string ) BatchOption {
	return func( request map[ string ]any ) { request[ "if_feed" ] = feed }
}

// Batch sends up to MaxBatch ops, run in order in one transaction, each
// document at most once. results has one for each op, in order; without
// AllOrNothing some may be refused while the rest applied. Sending the same
// ops again after a lost answer is safe.
func ( client *Client ) Batch( ctx context.Context , ops []Op , options ...BatchOption ) ( results []OpResult , err error ) {
	request := map[ string ]any{ "ops": ops }
	for _ , option := range options { option( request ) }
	var reply struct {
		Results []struct {
			refusal
			Status     int    `json:"status"`
			Collection string `json:"collection"`
			ID         string `json:"id"`
			Doc        Meta   `json:"doc"`
			Repeated   bool   `json:"repeated"`
		} `json:"results"`
	}
	err = client.call( ctx , http.MethodPost , "/api/docs/batch" , request , &reply )
	if err != nil && errors.Is( err , ErrBatchRefused ) == false { return }
	if len( reply.Results ) != len( ops ) { return nil , ErrCorrupt }
	stale := false
	for _ , row := range reply.Results {
		result := OpResult{ Meta: row.Doc }
		result.Collection , result.ID , result.Repeated = row.Collection , row.ID , row.Repeated
		if row.Status != http.StatusOK { result.Err = row.refusal.err( row.Status ) }
		stale = stale || errors.Is( result.Err , ErrStaleKey )
		results = append( results , result )
	}
	// Keys rotated since they were cached: the next SetOp fetches them.
	if stale { client.forget() }
	return
}
