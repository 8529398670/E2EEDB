package client

import (
	bufio "bufio"
	context "context"
	json "encoding/json"
	errors "errors"
	http "net/http"
	strings "strings"
	time "time"
)

// Access is what this client's key may do (Client.Access).
type Access struct {
	// Collection is the one an access token is for; "" for the whole account.
	Collection string `json:"collection"`
	Write      bool   `json:"write"`
	// ExpiresAt is when the API key stops working; nil when it does not.
	ExpiresAt    *time.Time `json:"expires_at"`
	UsedBytes    int64      `json:"used_bytes"`
	DocCount     int        `json:"doc_count"`
	QuotaBytes   int64      `json:"quota_bytes"` // 0: no quota
	MaxDocBytes  int        `json:"max_doc_bytes"`
	MaxBatch     int        `json:"max_batch"`
	MaxBodyBytes int        `json:"max_body_bytes"`
	// RateLimit is how many requests the key may make every WindowSeconds.
	RateLimit     int `json:"rate_limit"`
	WindowSeconds int `json:"window_seconds"`
}

// Access is what the client's key reaches and may do, when it expires, what
// is used, and the limits.
func ( client *Client ) Access( ctx context.Context ) ( access Access , err error ) {
	err = client.call( ctx , http.MethodGet , "/api/docs/access" , nil , &access )
	return
}

// Ref names one document.
type Ref struct {
	Collection string `json:"collection"`
	ID         string `json:"id"`
}

// Found is one document GetMany read. Err is ErrNotFound when there is none,
// and ErrWrongKey or ErrCorrupt for one that could not be opened.
type Found struct {
	Meta
	Data json.RawMessage
	Err  error
}

// GetMany reads any number of documents, decrypted, in the order asked for:
// one request for every hundred (or 8 MiB).
func ( client *Client ) GetMany( ctx context.Context , refs []Ref ) ( found []Found , err error ) {
	err = client.readMany( ctx , refs , func( ref Ref , meta Meta , envelope string ) ( open_err error ) {
		row := Found{ Meta: meta , Err: ErrNotFound }
		if envelope != "" { row.Err = client.open( ctx , ref.Collection , ref.ID , meta , envelope , &row.Data ) }
		if row.Err != nil && errors.Is( row.Err , ErrNotFound ) == false && errors.Is( row.Err , ErrWrongKey ) == false && errors.Is( row.Err , ErrCorrupt ) == false { return row.Err }
		found = append( found , row )
		return
	} )
	if err != nil { found = nil }
	return
}

// readMany calls each with every document in refs, in order, still sealed;
// envelope is "" for one that is not there.
func ( client *Client ) readMany( ctx context.Context , refs []Ref , each func( ref Ref , meta Meta , envelope string ) error ) ( err error ) {
	for len( refs ) > 0 {
		var reply struct {
			Docs []struct {
				Ref
				Doc *struct {
					Meta
					Body string `json:"body"`
				} `json:"doc"`
			} `json:"docs"`
		}
		asked := refs[ :min( len( refs ) , MaxBatch ) ]
		if err = client.call( ctx , http.MethodPost , "/api/docs/get" , map[ string ]any{ "docs": asked } , &reply ); err != nil { return }
		if len( reply.Docs ) == 0 || len( reply.Docs ) > len( asked ) { return ErrCorrupt }
		for index , row := range reply.Docs {
			if row.Ref != asked[ index ] { return ErrCorrupt }
			meta , envelope := Meta{ Collection: row.Collection , ID: row.ID } , ""
			if row.Doc != nil { meta , envelope = row.Doc.Meta , row.Doc.Body }
			if err = each( asked[ index ] , meta , envelope ); err != nil { return }
		}
		refs = refs[ len( reply.Docs ): ]
	}
	return
}

// Update reads collection/id into a T, lets change edit it, and writes it
// back, starting over with the newer document whenever someone else wrote in
// between, so no edit is lost. found is false, and value a zero T, when there
// is no document yet. change may run several times, so it should only edit
// value; an error from it stops the update and is returned.
//
//	_ , err = client.Update( ctx , store , "stock" , "shirts" , func( item *Item , found bool ) error {
//		item.Count--
//		return nil
//	} )
func Update[ T any ]( ctx context.Context , client *Client , collection string , id string , change func( value *T , found bool ) error , options ...WriteOption ) ( meta Meta , err error ) {
	for attempt := 0 ; ; attempt++ {
		var value T
		current , get_err := client.Get( ctx , collection , id , &value )
		if get_err != nil && errors.Is( get_err , ErrNotFound ) == false { return meta , get_err }
		found := get_err == nil
		if err = change( &value , found ); err != nil { return }
		condition := MustNotExist()
		if found { condition = IfVersion( current.Version ) }
		meta , err = client.Set( ctx , collection , id , value , append( append( []WriteOption{} , options... ) , condition )... )
		if errors.Is( err , ErrConflict ) == false || attempt >= 20 { return }
		// Someone else is writing it too: give way a moment.
		wait , _ := retryIn( nil , err , min( attempt , 3 ) , true )
		select {
		case <-ctx.Done(): return meta , ctx.Err()
		case <-time.After( wait / 10 ):
		}
	}
}

// Heard is one event of Listen.
type Heard struct {
	// Folders: a collection was made, renamed, moved, deleted or given other
	// keys. The other fields are then empty.
	Folders bool
	// Feed and Seq are the account's feed and the newest change number this
	// client can see: call Changes (or ChangedDocs) when they are not the ones
	// it has.
	Feed string `json:"feed"`
	Seq  int64  `json:"seq"`
}

// silence is how long Listen waits for a word from the server, which sends
// one every 15 seconds, before it takes the connection for dead.
var silence = 45 * time.Second

// Listen calls heard whenever there is something new to fetch, at once when
// it connects and then as it happens, connecting again by itself when the
// connection drops. It returns when ctx ends, or when the server says no (the
// key was revoked, say).
func ( client *Client ) Listen( ctx context.Context , heard func( event Heard ) ) ( err error ) {
	for attempt := 0 ; ; {
		connected , refused := client.listenOnce( ctx , heard )
		if ctx.Err() != nil { return ctx.Err() }
		if refused != nil { return refused }
		if connected { attempt = 0 }
		wait , _ := retryIn( nil , errors.New( "lost" ) , min( attempt , 6 ) , true )
		attempt++
		select {
		case <-ctx.Done(): return ctx.Err()
		case <-time.After( wait ):
		}
	}
}

// listenOnce is one connection. refused is the server saying no for good.
func ( client *Client ) listenOnce( ctx context.Context , heard func( event Heard ) ) ( connected bool , refused error ) {
	ctx , cancel := context.WithCancel( ctx )
	defer cancel()
	quiet := time.AfterFunc( silence , cancel )
	defer quiet.Stop()
	request , err := http.NewRequestWithContext( ctx , http.MethodGet , client.base + "/api/docs/stream" , nil )
	if err != nil { return false , err }
	request.Header.Set( "Authorization" , "Bearer " + client.apiKey )
	request.Header.Set( "Accept" , "text/event-stream" )
	// The same client without its timeout, which covers a whole answer.
	endless := *client.http
	endless.Timeout = 0
	response , err := endless.Do( request )
	if err != nil { return }
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusUnauthorized , response.StatusCode == http.StatusForbidden , response.StatusCode == http.StatusNotFound:
		var said refusal
		json.NewDecoder( response.Body ).Decode( &said )
		return false , said.err( response.StatusCode )
	case response.StatusCode != http.StatusOK:
		return
	}
	lines := bufio.NewScanner( response.Body )
	name := ""
	for lines.Scan() {
		quiet.Reset( silence )
		field , value , _ := strings.Cut( lines.Text() , ":" )
		value = strings.TrimPrefix( value , " " )
		switch {
		case field == "event":
			name = value
		case field == "data" && name == "folders":
			heard( Heard{ Folders: true } )
		case field == "data" && name == "docs":
			event := Heard{}
			if json.Unmarshal( []byte( value ) , &event ) == nil {
				connected = true
				event.Folders = false
				heard( event )
			}
		}
	}
	return
}
