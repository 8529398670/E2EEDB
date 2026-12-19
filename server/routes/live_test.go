package routes

import (
	bytes "bytes"
	context "context"
	rand "crypto/rand"
	sql "database/sql"
	json "encoding/json"
	errors "errors"
	http "net/http"
	exec "os/exec"
	strings "strings"
	sync "sync"
	testing "testing"
	time "time"

	fiber "github.com/gofiber/fiber/v3"

	client "github.com/8529398670/E2EEDB/client"
	docstore "github.com/8529398670/E2EEDB/server/docstore"
	models "github.com/8529398670/E2EEDB/server/models"
)

// Reading many documents, what a key may do, the live stream, and
// attachments, over the real routes and with the Go client.

func TestGetManyAndAccess( t *testing.T ) {
	fixture := newAuthFixture( t )
	reader , writer := scopedPair( t , fixture )
	full := issueKey( t , fixture , fixture.alice , models.RoleUser )
	if status , reply := fixture.withKey( t , writer , http.MethodPost , "/api/collections/shared/docs/a" , fiber.Map{ "body": fakeCollectionEnvelope( 2 ) } ); status != 200 { t.Fatalf( "%d %v" , status , reply ) }
	ask := fiber.Map{ "docs": []fiber.Map{ { "collection": "private" , "id": "p" } , { "collection": "shared" , "id": "a" } , { "collection": "shared" , "id": "none" } , { "collection": "nowhere" , "id": "a" } } }
	for key , want := range map[ string ][]bool{ reader: { false , true , false , false } , full: { true , true , false , false } } {
		status , reply := fixture.withKey( t , key , http.MethodPost , "/api/docs/get" , ask )
		if status != 200 || reply[ "more" ] != false { t.Fatalf( "%d %v" , status , reply ) }
		for index , row := range rowsOf( t , reply , "docs" ) {
			if ( row[ "doc" ] != nil ) != want[ index ] { t.Errorf( "%d: %v" , index , row ) }
		}
	}
	if status , _ := fixture.withKey( t , full , http.MethodPost , "/api/docs/get" , fiber.Map{ "docs": []fiber.Map{ { "collection": "a b" , "id": "a" } } } ); status != 400 { t.Errorf( "bad id: %d" , status ) }
	viewer := issueKey( t , fixture , fixture.alice , models.RoleViewer )
	if status , reply := fixture.withKey( t , viewer , http.MethodPost , "/api/docs/get" , ask ); status != 200 { t.Errorf( "a viewer may read: %d %v" , status , reply ) }

	_ , reply := fixture.withKey( t , reader , http.MethodGet , "/api/docs/access" , nil )
	if reply[ "collection" ] != "shared" || reply[ "write" ] != false || reply[ "doc_count" ] != float64( 1 ) || reply[ "expires_at" ] == nil { t.Errorf( "reader: %v" , reply ) }
	if _ , reply = fixture.withKey( t , writer , http.MethodGet , "/api/docs/access" , nil ); reply[ "write" ] != true { t.Errorf( "writer: %v" , reply ) }
	if _ , reply = fixture.withKey( t , full , http.MethodGet , "/api/docs/access" , nil ); reply[ "collection" ] != "" || reply[ "write" ] != true || reply[ "doc_count" ] != float64( 2 ) { t.Errorf( "full: %v" , reply ) }
	if _ , reply = fixture.withKey( t , viewer , http.MethodGet , "/api/docs/access" , nil ); reply[ "write" ] != false { t.Errorf( "viewer: %v" , reply ) }
}

// heardBy collects what one listening client hears.
type heardBy struct {
	lock   sync.Mutex
	events []client.Heard
	ended  chan error
}

func listen( t *testing.T , store *client.Client ) ( ears *heardBy ) {
	ears = &heardBy{ ended: make( chan error , 1 ) }
	ctx , cancel := context.WithCancel( context.Background() )
	t.Cleanup( cancel )
	go func() {
		ears.ended <- store.Listen( ctx , func( event client.Heard ) {
			ears.lock.Lock()
			defer ears.lock.Unlock()
			ears.events = append( ears.events , event )
		} )
	}()
	return
}

func ( ears *heardBy ) wait( t *testing.T , what string , is func( event client.Heard ) bool ) {
	t.Helper()
	for end := time.Now().Add( 5 * time.Second ) ; time.Now().Before( end ) ; time.Sleep( 10 * time.Millisecond ) {
		ears.lock.Lock()
		for _ , event := range ears.events {
			if is( event ) {
				ears.events = nil
				ears.lock.Unlock()
				return
			}
		}
		ears.lock.Unlock()
	}
	t.Fatalf( "never heard %s" , what )
}

func ( ears *heardBy ) count() int {
	ears.lock.Lock()
	defer ears.lock.Unlock()
	return len( ears.events )
}

func TestListen( t *testing.T ) {
	fixture := newAuthFixture( t )
	base := serve( t , fixture )
	t.Cleanup( fixture.handlers.CloseStreams )
	master , _ := client.GenerateKey()
	ctx := context.Background()
	owner , err := client.New( base , issueKey( t , fixture , fixture.alice , models.RoleUser ) , master )
	if err != nil { t.Fatal( err ) }
	first , err := owner.Set( ctx , "shared" , "a" , 1 )
	if err != nil { t.Fatal( err ) }
	if _ , err = owner.Set( ctx , "private" , "p" , 1 ); err != nil { t.Fatal( err ) }
	shared , err := owner.PrepareShare( ctx , "shared" , true )
	if err != nil { t.Fatal( err ) }
	credential , key , err := models.IssueScopedAPIKey( fixture.store , fixture.alice.ID , "scoped" , models.KeyScope{ Collection: "shared" , Write: true , Born: bornOf( t , fixture , "shared" ) } , time.Hour )
	if err != nil { t.Fatal( err ) }
	token , err := client.NewAccessToken( credential , shared )
	if err != nil { t.Fatal( err ) }
	guest , err := client.NewScoped( base , token )
	if err != nil { t.Fatal( err ) }

	everything , err := owner.Changes( ctx , 0 , 100 )
	if err != nil { t.Fatal( err ) }
	inside , err := guest.Changes( ctx , 0 , 100 )
	if err != nil || inside.NextSince >= everything.NextSince || inside.NextSince < first.Seq { t.Fatalf( "%+v %+v %v" , inside , everything , err ) }

	all , some := listen( t , owner ) , listen( t , guest )
	all.wait( t , "the opening" , func( event client.Heard ) bool { return event.Seq == everything.NextSince && event.Feed == everything.Feed } )
	some.wait( t , "its own newest change" , func( event client.Heard ) bool { return event.Seq == inside.NextSince } )

	// Elsewhere in the account: the owner hears, the access key does not.
	hidden , err := owner.Set( ctx , "private" , "q" , 2 )
	if err != nil { t.Fatal( err ) }
	if _ , err = owner.CreateCollection( ctx , client.NewCollection{ Name: "More" } ); err != nil { t.Fatal( err ) }
	all.wait( t , "the write" , func( event client.Heard ) bool { return event.Seq >= hidden.Seq } )
	time.Sleep( 300 * time.Millisecond )
	if some.count() != 0 { t.Fatalf( "an access key heard about the rest of the account: %v" , some.events ) }

	seen , err := guest.Set( ctx , "shared" , "b" , 3 )
	if err != nil { t.Fatal( err ) }
	some.wait( t , "a write in its folder" , func( event client.Heard ) bool { return event.Seq == seen.Seq } )
	if _ , err = guest.CreateCollection( ctx , client.NewCollection{ Name: "Sub" , Parent: "shared" } ); err != nil { t.Fatal( err ) }
	some.wait( t , "a new folder" , func( event client.Heard ) bool { return event.Folders } )

	// Revoked, it is over, as soon as the stream next looks.
	if err = models.RevokeAPIKey( fixture.store , key.ID ); err != nil { t.Fatal( err ) }
	if _ , err = owner.Set( ctx , "shared" , "a" , 4 ); err != nil { t.Fatal( err ) }
	select {
	case err = <-some.ended:
		if err == nil || errors.Is( err , context.Canceled ) { t.Fatalf( "ended with %v" , err ) }
	case <-time.After( 5 * time.Second ):
		t.Fatal( "a revoked key is still listening" )
	}

	// A restored backup starts another feed, and an open stream says so.
	all.wait( t , "the last write" , func( event client.Heard ) bool { return event.Feed != "" } )
	raw , err := sql.Open( "sqlite" , docstore.PathIn( fixture.store.Dir() ) )
	if err != nil { t.Fatal( err ) }
	defer raw.Close()
	if _ , err = raw.Exec( `PRAGMA busy_timeout = 5000; UPDATE counters SET feed = 'another'` ); err != nil { t.Fatal( err ) }
	if _ , err = owner.Set( ctx , "shared" , "a" , 5 ); err != nil { t.Fatal( err ) }
	all.wait( t , "the new feed" , func( event client.Heard ) bool { return event.Feed == "another" } )
}

func TestStreamsPerKeyAreLimited( t *testing.T ) {
	streams := newDocStreams()
	for n := 0 ; n < docStreamsPerKey ; n++ {
		if streams.take( "k" ) == false { t.Fatalf( "refused at %d" , n ) }
	}
	if streams.take( "k" ) || streams.take( "other" ) == false { t.Fatal( "the limit is one key's" ) }
	streams.give( "k" )
	if streams.take( "k" ) == false { t.Fatal( "one ended, one more may start" ) }
}

func TestUpdateLosesNothing( t *testing.T ) {
	fixture := newAuthFixture( t )
	base := serve( t , fixture )
	master , _ := client.GenerateKey()
	store , _ := client.New( base , issueKey( t , fixture , fixture.alice , models.RoleUser ) , master )
	ctx := context.Background()
	type counter struct { Count int; Seen []string }
	var group sync.WaitGroup
	for worker := 0 ; worker < 4 ; worker++ {
		group.Add( 1 )
		go func() {
			defer group.Done()
			for n := 0 ; n < 5 ; n++ {
				if _ , err := client.Update( ctx , store , "stock" , "shirts" , func( value *counter , found bool ) error {
					if found == ( value.Count == 0 ) { t.Errorf( "found %v with %+v" , found , value ) }
					value.Count++
					return nil
				} ); err != nil { t.Error( err ) }
			}
		}()
	}
	group.Wait()
	var end counter
	if _ , err := store.Get( ctx , "stock" , "shirts" , &end ); err != nil || end.Count != 20 { t.Fatalf( "%+v %v" , end , err ) }
	stop := errors.New( "stop" )
	if _ , err := client.Update( ctx , store , "stock" , "shirts" , func( *counter , bool ) error { return stop } ); err != stop { t.Fatal( err ) }
}

func TestFiles( t *testing.T ) {
	fixture := newAuthFixture( t )
	base := serve( t , fixture )
	master , _ := client.GenerateKey()
	store , _ := client.New( base , issueKey( t , fixture , fixture.alice , models.RoleUser ) , master )
	ctx := context.Background()
	if _ , err := store.Set( ctx , "photos" , "album" , map[ string ]any{ "n": 1 } ); err != nil { t.Fatal( err ) }
	photo := make( []byte , 1_000_000 )
	rand.Read( photo )
	file , err := store.PutFile( ctx , "photos" , "cat.jpg" , "image/jpeg" , bytes.NewReader( photo ) )
	if err != nil || file.Size != 1_000_000 { t.Fatalf( "%+v %v" , file , err ) }
	same := func( when string ) {
		t.Helper()
		var out bytes.Buffer
		if err := store.GetFile( ctx , file , &out ); err != nil || bytes.Equal( out.Bytes() , photo ) == false { t.Fatalf( "%s: %v" , when , err ) }
	}
	same( "fresh" )
	empty , err := store.PutFile( ctx , "photos" , "" , "" , strings.NewReader( "" ) )
	if err != nil { t.Fatal( err ) }
	if err = store.GetFile( ctx , empty , &bytes.Buffer{} ); err != nil { t.Fatal( err ) }

	// The feed names the parts and never carries them; Each leaves them out.
	page , err := store.ChangedDocs( ctx , 0 , 100 )
	if err != nil || len( page.Docs ) != 4 { t.Fatalf( "%d %v" , len( page.Docs ) , err ) }
	for _ , doc := range page.Docs {
		if doc.Err != nil || ( doc.Data == nil ) != ( doc.ID != "album" ) { t.Errorf( "%s: %v %v" , doc.ID , doc.Err , doc.Data != nil ) }
	}
	raw , err := fixture.docs().Changes( fixture.alice.ID , docstore.ChangesQuery{ Limit: 100 , Bodies: true } )
	if err != nil { t.Fatal( err ) }
	for _ , doc := range raw.Docs {
		if strings.HasPrefix( doc.ID , docstore.FilePartPrefix ) && ( doc.Body != nil || doc.Size == 0 ) { t.Errorf( "%s: the feed carries a part" , doc.ID ) }
	}
	count := 0
	if err = store.Each( ctx , "photos" , func( client.Meta , json.RawMessage ) error { count++; return nil } ); err != nil || count != 1 { t.Fatalf( "Each: %d %v" , count , err ) }

	// New keys: every part is sealed again, byte for byte the same file.
	rotation , err := store.RotateKeys( ctx , "photos" )
	if err != nil || len( rotation.Dropped ) != 0 { t.Fatalf( "%+v %v" , rotation , err ) }
	same( "rotated" )

	// A part swapped for another, or gone, is never a good file.
	swapped := file
	swapped.Hash = empty.Hash
	if err = store.GetFile( ctx , swapped , &bytes.Buffer{} ); errors.Is( err , client.ErrCorrupt ) == false { t.Fatal( err ) }
	shorter := file
	shorter.Size -= 400000
	if err = store.GetFile( ctx , shorter , &bytes.Buffer{} ); errors.Is( err , client.ErrCorrupt ) == false { t.Fatal( err ) }
	if err = store.DeleteFile( ctx , file ); err != nil { t.Fatal( err ) }
	if err = store.DeleteFile( ctx , file ); err != nil { t.Fatalf( "again: %v" , err ) }
	if err = store.GetFile( ctx , file , &bytes.Buffer{} ); errors.Is( err , client.ErrNotFound ) == false { t.Fatal( err ) }

	// One that fails half way leaves nothing behind.
	if _ , err = store.PutFile( ctx , "photos" , "" , "" , &brokenReader{ left: 800000 } ); err == nil { t.Fatal( "no error" ) }
	if docs , _ , _ := store.List( ctx , "photos" , 0 , 100 ); len( docs ) != 1 { t.Fatalf( "left behind: %v" , docs ) }
}

type brokenReader struct { left int }

func ( reader *brokenReader ) Read( into []byte ) ( n int , err error ) {
	if reader.left <= 0 { return 0 , errors.New( "unplugged" ) }
	n = min( len( into ) , reader.left )
	reader.left -= n
	return
}

// The browser's sync engine (static/js/docs_sync.js) over the real routes,
// as scripts/check_docs_sync.js drives it.
func TestBrowserSync( t *testing.T ) {
	node , err := exec.LookPath( "node" )
	if err != nil { t.Skip( "node is not installed" ) }
	fixture := newAuthFixture( t )
	base := serve( t , fixture )
	t.Cleanup( fixture.handlers.CloseStreams )
	master , _ := client.GenerateKey()
	api_key := issueKey( t , fixture , fixture.alice , models.RoleUser )
	ctx := context.Background()
	owner , _ := client.New( base , api_key , master )
	if _ , err = owner.Set( ctx , "shared" , "seed" , 1 ); err != nil { t.Fatal( err ) }
	if _ , err = owner.Delete( ctx , "shared" , "seed" ); err != nil { t.Fatal( err ) }
	shared , err := owner.PrepareShare( ctx , "shared" , true )
	if err != nil { t.Fatal( err ) }
	credential , _ , err := models.IssueScopedAPIKey( fixture.store , fixture.alice.ID , "scoped" , models.KeyScope{ Collection: "shared" , Write: true , Born: bornOf( t , fixture , "shared" ) } , time.Hour )
	if err != nil { t.Fatal( err ) }
	token , err := client.NewAccessToken( credential , shared )
	if err != nil { t.Fatal( err ) }
	output , err := exec.Command( node , "../../scripts/check_docs_sync.js" , base , api_key , master , token ).CombinedOutput()
	if err != nil { t.Fatalf( "%s" , output ) }
}
