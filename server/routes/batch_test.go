package routes

import (
	http "net/http"
	strconv "strconv"
	strings "strings"
	testing "testing"
	time "time"

	fiber "github.com/gofiber/fiber/v3"

	docstore "github.com/8529398670/E2EEDB/server/docstore"
	models "github.com/8529398670/E2EEDB/server/models"
)

// POST /api/docs/batch, the bodies and feed id in GET /api/changes, and
// requests sent again, over the real routes: what a client reads, and that a
// scoped key gets all of it inside its folder and none of it outside.

func rowsOf( t *testing.T , reply map[ string ]any , field string ) ( rows []map[ string ]any ) {
	t.Helper()
	list , ok := reply[ field ].( []any )
	if ok == false { t.Fatalf( "no %s in %v" , field , reply ) }
	for _ , each := range list { rows = append( rows , each.( map[ string ]any ) ) }
	return
}

// scopedPair is a read and a read/write key for alice's folder "shared",
// beside her folder "private" holding document p.
func scopedPair( t *testing.T , fixture *authFixture ) ( reader string , writer string ) {
	t.Helper()
	limits := docstore.Limits{ MaxDocBytes: 1 << 20 }
	for _ , id := range []string{ "shared" , "private" } {
		if _ , err := fixture.docs().CreateCollection( fixture.alice.ID , id , docstore.CollectionChange{} , limits ); err != nil { t.Fatal( err ) }
	}
	full := issueKey( t , fixture , fixture.alice , models.RoleUser )
	if status , reply := fixture.withKey( t , full , http.MethodPost , "/api/collections/private/docs/p" , fiber.Map{ "body": fakeCollectionEnvelope( 1 ) } ); status != 200 { t.Fatalf( "%d %v" , status , reply ) }
	for _ , write := range []bool{ false , true } {
		key , _ , err := models.IssueScopedAPIKey( fixture.store , fixture.alice.ID , "scoped" , models.KeyScope{ Collection: "shared" , Write: write , Born: bornOf( t , fixture , "shared" ) } , time.Hour )
		if err != nil { t.Fatal( err ) }
		if write { writer = key } else { reader = key }
	}
	return
}

func TestBatchRoute( t *testing.T ) {
	fixture := newAuthFixture( t )
	key := issueKey( t , fixture , fixture.alice , models.RoleUser )
	batch := func( body fiber.Map ) ( int , map[ string ]any ) { return fixture.withKey( t , key , http.MethodPost , "/api/docs/batch" , body ) }
	create := fiber.Map{ "op": "set" , "collection": "notes" , "id": "a" , "body": fakeEnvelope( 1 ) , "if_version": 0 }

	status , reply := batch( fiber.Map{ "ops": []fiber.Map{
		create,
		{ "op": "set" , "collection": "notes" , "id": "bad id" , "body": fakeEnvelope( 1 ) },
		{ "op": "set" , "collection": "notes" , "id": "plain" , "body": "bm90IGFuIGVudmVsb3Bl" },
		{ "op": "delete" , "collection": "notes" , "id": "none" },
		{ "op": "delete" , "collection": "notes" , "id": "zero" , "if_version": 0 },
	} } )
	if status != 200 { t.Fatalf( "%d %v" , status , reply ) }
	rows := rowsOf( t , reply , "results" )
	for index , want := range []float64{ 200 , 400 , 400 , 404 , 400 } {
		if rows[ index ][ "status" ] != want { t.Errorf( "op %d: %v, want %v" , index , rows[ index ] , want ) }
	}
	doc := rows[ 0 ][ "doc" ].( map[ string ]any )
	if doc[ "version" ] != float64( 1 ) || doc[ "deleted" ] != false || rows[ 0 ][ "repeated" ] != nil || rows[ 0 ][ "id" ] != "a" { t.Fatalf( "%v" , rows[ 0 ] ) }

	// All or nothing: the conflict is named, the good one waits, and the
	// one that landed before says so.
	status , reply = batch( fiber.Map{ "atomic": true , "ops": []fiber.Map{
		create,
		{ "op": "set" , "collection": "notes" , "id": "b" , "body": fakeEnvelope( 2 ) , "if_version": 0 },
		{ "op": "set" , "collection": "notes" , "id": "c" , "body": fakeEnvelope( 3 ) , "if_version": 5 },
	} } )
	if status != 409 || reply[ "error" ] != "batch_refused" { t.Fatalf( "%d %v" , status , reply ) }
	rows = rowsOf( t , reply , "results" )
	if rows[ 0 ][ "status" ] != float64( 200 ) || rows[ 0 ][ "repeated" ] != true { t.Fatalf( "landed: %v" , rows[ 0 ] ) }
	if rows[ 1 ][ "status" ] != float64( 424 ) || rows[ 1 ][ "error" ] != "not_applied" || rows[ 1 ][ "doc" ] != nil { t.Fatalf( "waiting: %v" , rows[ 1 ] ) }
	if rows[ 2 ][ "status" ] != float64( 409 ) || rows[ 2 ][ "current_version" ] != float64( 0 ) || rows[ 2 ][ "live" ] != false { t.Fatalf( "conflict: %v" , rows[ 2 ] ) }
	if status , _ = fixture.withKey( t , key , http.MethodGet , "/api/collections/notes/docs/b" , nil ); status != 404 { t.Fatalf( "b was written: %d" , status ) }

	// Refused whole.
	many := []fiber.Map{}
	for n := 0 ; n <= maxBatch ; n++ { many = append( many , fiber.Map{ "op": "delete" , "collection": "notes" , "id": "d" + strconv.Itoa( n ) } ) }
	for name , body := range map[ string ]fiber.Map{
		"none":     { "ops": []fiber.Map{} },
		"missing":  {},
		"too many": { "ops": many },
		"twice":    { "ops": []fiber.Map{ create , { "op": "delete" , "collection": "notes" , "id": "a" } } },
		"bad op":   { "ops": []fiber.Map{ { "op": "move" , "collection": "notes" , "id": "a" } } },
		"unknown":  { "ops": []fiber.Map{ { "op": "delete" , "collection": "notes" , "id": "a" , "surprise": 1 } } },
	} {
		if status , reply = batch( body ); status != 400 { t.Errorf( "%s: %d %v" , name , status , reply ) }
	}
	if status , reply = batch( fiber.Map{ "ops": many[ :maxBatch ] } ); status != 200 { t.Fatalf( "a full batch: %d %v" , status , reply ) }
	if status , reply = batch( fiber.Map{ "if_feed": "other" , "ops": many[ :1 ] } ); status != 409 || reply[ "error" ] != "feed_changed" { t.Fatalf( "feed: %d %v" , status , reply ) }

	// A document too big is its own refusal, with the limit.
	fixture.cfg.Docs = fixture.cfg.Docs.Limits()
	fixture.cfg.Docs.MaxDocBytes = docstore.EnvelopeMasterMin + 4
	_ , reply = batch( fiber.Map{ "ops": []fiber.Map{ { "op": "set" , "collection": "notes" , "id": "big" , "body": fakeEnvelope( 1 ) } } } )
	if row := rowsOf( t , reply , "results" )[ 0 ]; row[ "status" ] != float64( 413 ) || row[ "error" ] != "doc_too_large" || row[ "max_bytes" ] != float64( docstore.EnvelopeMasterMin + 4 ) { t.Fatalf( "%v" , row ) }
	_ , reply = fixture.withKey( t , key , http.MethodGet , "/api/collections" , nil )
	if reply[ "max_batch" ] != float64( maxBatch ) || reply[ "max_body_bytes" ] != float64( fixture.cfg.BodyLimit ) { t.Fatalf( "limits: %v" , reply ) }
}

func TestBatchFromABrowserNeedsTheCSRFToken( t *testing.T ) {
	fixture := newAuthFixture( t )
	client := fixture.signIn( t , fixture.alice.ID )
	body := fiber.Map{ "ops": []fiber.Map{ { "op": "set" , "collection": "notes" , "id": "a" , "body": fakeEnvelope( 1 ) } } }
	if status , _ := client.post( t , "/api/docs/batch" , body ); status != 403 { t.Fatalf( "no token: %d" , status ) }
	if status , reply := send( t , client , "/api/docs/batch" , body ); status != 200 { t.Fatalf( "with token: %d %v" , status , reply ) }
	if status , _ := fixture.browser().do( t , http.MethodPost , "/api/docs/batch" , body ); status != 401 && status != 403 { t.Fatalf( "signed out: %d" , status ) }
}

func TestScopedKeysBatchAndSyncInsideTheirFolder( t *testing.T ) {
	fixture := newAuthFixture( t )
	reader , writer := scopedPair( t , fixture )
	ops := fiber.Map{ "ops": []fiber.Map{
		{ "op": "set" , "collection": "shared" , "id": "s" , "body": fakeCollectionEnvelope( 2 ) , "if_version": 0 },
		{ "op": "set" , "collection": "private" , "id": "p" , "body": fakeCollectionEnvelope( 1 ) , "if_version": 9 },
		{ "op": "delete" , "collection": "private" , "id": "p2" },
		{ "op": "set" , "collection": "fresh" , "id": "x" , "body": fakeCollectionEnvelope( 2 ) },
		{ "op": "set" , "collection": "shared" , "id": "master" , "body": fakeEnvelope( 2 ) },
	} }
	if status , reply := fixture.withKey( t , reader , http.MethodPost , "/api/docs/batch" , ops ); status != 403 || reply[ "error" ] != "read_only" { t.Fatalf( "reader: %d %v" , status , reply ) }
	status , reply := fixture.withKey( t , writer , http.MethodPost , "/api/docs/batch" , ops )
	if status != 200 { t.Fatalf( "writer: %d %v" , status , reply ) }
	for index , want := range []float64{ 200 , 404 , 404 , 404 , 400 } {
		if row := rowsOf( t , reply , "results" )[ index ]; row[ "status" ] != want || ( want == 404 && ( row[ "error" ] != "no such collection" || row[ "current_version" ] != nil ) ) { t.Errorf( "op %d: %v" , index , row ) }
	}
	if status , _ = fixture.withKey( t , writer , http.MethodPost , "/api/docs/batch" , fiber.Map{ "ops": []fiber.Map{ { "op": "delete" , "collection": "private" , "id": "p" } } } ); status != 200 { t.Fatalf( "%d" , status ) }
	if _ , err := fixture.docs().Get( fixture.alice.ID , "private" , "p" ); err != nil { t.Fatalf( "a scoped key deleted outside its folder: %v" , err ) }
	// Sent again: the same answer, marked.
	_ , reply = fixture.withKey( t , writer , http.MethodPost , "/api/docs/batch" , ops )
	if rowsOf( t , reply , "results" )[ 0 ][ "repeated" ] != true { t.Fatalf( "again: %v" , reply ) }

	for _ , key := range []string{ reader , writer } {
		status , reply = fixture.withKey( t , key , http.MethodGet , "/api/changes?include_body=true" , nil )
		rows := rowsOf( t , reply , "changes" )
		if status != 200 || reply[ "feed" ] == "" || len( rows ) != 1 || rows[ 0 ][ "id" ] != "s" || rows[ 0 ][ "body" ] != fakeCollectionEnvelope( 2 ) { t.Fatalf( "feed: %d %v" , status , reply ) }
	}
	// The key dies with its folder's keys, for a batch as for the rest.
	if _ , err := fixture.docs().DeleteCollection( fixture.alice.ID , "shared" , docstore.DeleteOptions{} ); err != nil { t.Fatal( err ) }
	if status , _ = fixture.withKey( t , writer , http.MethodPost , "/api/docs/batch" , ops ); status != 404 { t.Fatalf( "after the folder went: %d" , status ) }
}

func TestChangesWithBodiesAndAFeed( t *testing.T ) {
	fixture := newAuthFixture( t )
	key := issueKey( t , fixture , fixture.alice , models.RoleUser )
	_ , first := fixture.withKey( t , key , http.MethodGet , "/api/changes" , nil )
	for n , id := range []string{ "a" , "b" } { fixture.withKey( t , key , http.MethodPost , "/api/collections/notes/docs/" + id , fiber.Map{ "body": fakeEnvelope( byte( n + 1 ) ) } ) }
	fixture.withKey( t , key , http.MethodPost , "/api/collections/notes/docs/a/delete" , fiber.Map{} )

	_ , plain := fixture.withKey( t , key , http.MethodGet , "/api/changes" , nil )
	for _ , row := range rowsOf( t , plain , "changes" ) { if _ , found := row[ "body" ]; found { t.Fatalf( "a body nobody asked for: %v" , row ) } }
	status , reply := fixture.withKey( t , key , http.MethodGet , "/api/changes?include_body=true" , nil )
	rows := rowsOf( t , reply , "changes" )
	if status != 200 || len( rows ) != 2 || rows[ 0 ][ "body" ] != fakeEnvelope( 2 ) || rows[ 1 ][ "deleted" ] != true || rows[ 1 ][ "body" ] != nil { t.Fatalf( "%d %v" , status , reply ) }
	if first[ "feed" ] != reply[ "feed" ] || len( reply[ "feed" ].( string ) ) != 32 { t.Fatalf( "feed: %v then %v" , first[ "feed" ] , reply[ "feed" ] ) }
	if status , reply = fixture.withKey( t , key , http.MethodGet , "/api/changes?since=999" , nil ); status != 410 || reply[ "error" ] != "sync_expired" { t.Fatalf( "ahead: %d %v" , status , reply ) }
	if status , _ = fixture.withKey( t , key , http.MethodGet , "/api/changes?include_body=1" , nil ); status != 400 { t.Fatalf( "include_body=1: %d" , status ) }
}

func TestSingleRoutesAnswerASecondSend( t *testing.T ) {
	fixture := newAuthFixture( t )
	key := issueKey( t , fixture , fixture.alice , models.RoleUser )
	path := "/api/collections/notes/docs/a"
	for index , want := range []any{ nil , true } {
		status , reply := fixture.withKey( t , key , http.MethodPost , path , fiber.Map{ "body": fakeEnvelope( 1 ) , "if_version": 0 } )
		if status != 200 || reply[ "version" ] != float64( 1 ) || reply[ "repeated" ] != want { t.Fatalf( "set %d: %d %v" , index , status , reply ) }
	}
	for index , want := range []any{ nil , true } {
		status , reply := fixture.withKey( t , key , http.MethodPost , path + "/delete" , fiber.Map{ "if_version": 1 } )
		if status != 200 || reply[ "version" ] != float64( 2 ) || reply[ "deleted" ] != true || reply[ "repeated" ] != want { t.Fatalf( "delete %d: %d %v" , index , status , reply ) }
	}
	if status , reply := fixture.withKey( t , key , http.MethodPost , path , fiber.Map{ "body": fakeEnvelope( 1 ) , "if_version": 0 + 1 } ); status != 409 || strings.Contains( reply[ "error" ].( string ) , "version_conflict" ) == false { t.Fatalf( "deleted since: %d %v" , status , reply ) }
}
