package routes

import (
	bytes "bytes"
	base64 "encoding/base64"
	json "encoding/json"
	errors "errors"
	testing "testing"

	fiber "github.com/gofiber/fiber/v3"

	apidoc "github.com/8529398670/E2EEDB/server/apidoc"
	db "github.com/8529398670/E2EEDB/server/db"
	docstore "github.com/8529398670/E2EEDB/server/docstore"
	models "github.com/8529398670/E2EEDB/server/models"
)

// testLock is lockbox text the server takes, for a folder under parent.
// Nothing here opens it.
func testLock( t *testing.T , parent string , fill byte ) ( lock string ) {
	t.Helper()
	field := func( size int ) string { return base64.StdEncoding.EncodeToString( bytes.Repeat( []byte{ fill } , size ) ) }
	text , err := json.Marshal( map[ string ]any{
		"parent": parent , "by": field( 16 ) , "key_id": field( 16 ) , "epoch": 1 ,
		"nonce_r": field( 24 ) , "read": field( 80 ) , "nonce_w": field( 24 ) , "write": field( 48 ) , "sig": field( 64 ) ,
	} )
	if err != nil { t.Fatal( err ) }
	lock = string( text )
	return
}

// testEnvelope is a collection envelope the server takes, sealed under the
// key testLock( ... , key ) names, with tail after it.
func testEnvelope( key byte , tail byte ) ( body []byte ) {
	body = append( bytes.Repeat( []byte{ key } , docstore.EnvelopeCollectionMin ) , bytes.Repeat( []byte{ tail } , 40 )... )
	body[ 0 ] = docstore.EnvelopeCollection
	return
}

func docsOf( t *testing.T , store *db.Store ) ( docs *docstore.Store ) {
	t.Helper()
	docs , err := docstore.For( store )
	if err != nil { t.Fatal( err ) }
	return
}

// putDocuments gives user a keyring, a folder "work" with a folder "plans"
// inside it, and a document in each.
func putDocuments( t *testing.T , store *db.Store , user_id uint64 ) {
	t.Helper()
	docs := docsOf( t , store )
	if _ , err := docs.SetKeyring( user_id , `{"ring":"sealed under the passphrase"}` , nil ); err != nil { t.Fatal( err ) }
	limits := docstore.Limits{ MaxDocBytes: 1 << 20 }
	work , plans , name := testLock( t , "" , 1 ) , testLock( t , "work" , 2 ) , "Plans"
	parent := "work"
	if _ , err := docs.CreateCollection( user_id , "work" , docstore.CollectionChange{ Lock: &work } , limits ); err != nil { t.Fatal( err ) }
	if _ , err := docs.CreateCollection( user_id , "plans" , docstore.CollectionChange{ Name: &name , Parent: &parent , Lock: &plans } , limits ); err != nil { t.Fatal( err ) }
	if _ , err := docs.Set( user_id , "work" , "notes" , testEnvelope( 1 , 7 ) , nil , limits ); err != nil { t.Fatal( err ) }
	if _ , err := docs.Set( user_id , "plans" , "q1" , testEnvelope( 2 , 8 ) , nil , limits ); err != nil { t.Fatal( err ) }
}

// hasDocuments is whether user has the keyring, folders and documents
// putDocuments gave, byte for byte.
func hasDocuments( t *testing.T , store *db.Store , user_id uint64 ) ( has bool ) {
	t.Helper()
	docs := docsOf( t , store )
	ring , err := docs.GetKeyring( user_id )
	if errors.Is( err , docstore.ErrNotFound ) { return }
	if err != nil { t.Fatal( err ) }
	if ring.Body != `{"ring":"sealed under the passphrase"}` { t.Fatalf( "keyring %q" , ring.Body ) }
	plans , err := docs.GetCollection( user_id , "plans" )
	if err != nil { t.Fatalf( "plans: %v" , err ) }
	if plans.Parent != "work" || plans.Name != "Plans" || plans.Lock != testLock( t , "work" , 2 ) { t.Fatalf( "%+v" , plans ) }
	for _ , each := range []struct {
		collection , id string
		key , tail      byte
	}{ { "work" , "notes" , 1 , 7 } , { "plans" , "q1" , 2 , 8 } } {
		doc , get_err := docs.Get( user_id , each.collection , each.id )
		if get_err != nil { t.Fatalf( "%s/%s: %v" , each.collection , each.id , get_err ) }
		if bytes.Equal( doc.Body , testEnvelope( each.key , each.tail ) ) == false { t.Fatalf( "%s/%s changed" , each.collection , each.id ) }
	}
	has = true
	return
}

// nothingIn is whether user has no keyring, folders or documents.
func nothingIn( t *testing.T , store *db.Store , user_id uint64 ) ( empty bool ) {
	t.Helper()
	docs := docsOf( t , store )
	if _ , err := docs.GetKeyring( user_id ); errors.Is( err , docstore.ErrNotFound ) == false { return }
	folders , total , err := docs.Collections( user_id , 0 , 100 )
	if err != nil { t.Fatal( err ) }
	usage , err := docs.Usage( user_id )
	if err != nil { t.Fatal( err ) }
	empty = total == 0 && len( folders ) == 0 && usage.Docs == 0
	return
}

// The documents move with their keyring, byte for byte, and leave the
// source once the move commits. What was shared stays behind, and says so.
func TestDocumentsMoveWithTheirKeyring( t *testing.T ) {
	fixture := newAuthFixture( t )
	setup := newMoveSetup( t , fixture )
	putDocuments( t , fixture.store , fixture.alice.ID )
	status , reply := setup.move( t , fixture.alice.ID , fiber.Map{} )
	if status != fiber.StatusOK || reply[ "source_deleted" ] != true { t.Fatalf( "%d %v" , status , reply ) }
	if got := part( t , reply , "documents" ); got[ "imported" ] != float64( 2 ) { t.Fatalf( "%v" , got ) }
	if behind := notTransferred( t , reply[ "not_transferred" ] ); behind[ "document_shares" ] == "" || behind[ "documents" ] != "" { t.Fatalf( "%v" , behind ) }
	moved_id := uint64( reply[ "user_id" ].( float64 ) )
	if hasDocuments( t , setup.store , moved_id ) == false { t.Fatal( "the documents did not arrive" ) }
	if nothingIn( t , fixture.store , fixture.alice.ID ) == false { t.Fatal( "the source kept its documents" ) }
	// The moved account writes on from there.
	docs := docsOf( t , setup.store )
	if _ , err := docs.Set( moved_id , "work" , "more" , testEnvelope( 1 , 9 ) , nil , docstore.Limits{ MaxDocBytes: 1 << 20 } ); err != nil { t.Fatal( err ) }
}

// A dry run checks the documents and writes none.
func TestADryRunMoveWritesNoDocuments( t *testing.T ) {
	fixture := newAuthFixture( t )
	setup := newMoveSetup( t , fixture )
	putDocuments( t , fixture.store , fixture.alice.ID )
	before := accountCount( t , setup.store )
	status , reply := setup.move( t , fixture.alice.ID , fiber.Map{ "dry_run": true } )
	if status != fiber.StatusOK || part( t , reply , "documents" )[ "imported" ] != float64( 2 ) { t.Fatalf( "%d %v" , status , reply ) }
	if accountCount( t , setup.store ) != before { t.Fatal( "a dry run made an account" ) }
	for user_id := uint64( 0 ); user_id < 50; user_id++ {
		if nothingIn( t , setup.store , user_id ) == false { t.Fatalf( "a dry run wrote documents for %d" , user_id ) }
	}
	if hasDocuments( t , fixture.store , fixture.alice.ID ) == false { t.Fatal( "a dry run touched the source" ) }
}

// Documents go only into an account with no keyring of its own: another
// keyring could not open them. The move is refused and nothing changes.
func TestDocumentsMoveOnlyIntoAnAccountWithoutAKeyring( t *testing.T ) {
	fixture := newAuthFixture( t )
	setup := newMoveSetup( t , fixture )
	putDocuments( t , fixture.store , fixture.alice.ID )
	into , _ := models.CreateUser( setup.store , "Ali" , models.RoleUser )
	if _ , err := docsOf( t , setup.store ).SetKeyring( into.ID , `{"ring":"another"}` , nil ); err != nil { t.Fatal( err ) }
	status , reply := setup.move( t , fixture.alice.ID , fiber.Map{ "into_user_id": into.ID } )
	if status != fiber.StatusConflict || reply[ "code" ] != "conflict" { t.Fatalf( "%d %v" , status , reply ) }
	ring , err := docsOf( t , setup.store ).GetKeyring( into.ID )
	if err != nil || ring.Body != `{"ring":"another"}` { t.Fatalf( "%v %+v" , err , ring ) }
	if len( playlistsOf( t , setup.store , into.ID ) ) != 0 { t.Fatal( "a refused move kept other parts" ) }
	if hasDocuments( t , fixture.store , fixture.alice.ID ) == false { t.Fatal( "a refused move touched the source" ) }

	// An account with no keyring and no documents takes them.
	empty , _ := models.CreateUser( setup.store , "Al" , models.RoleUser )
	status , reply = setup.move( t , fixture.alice.ID , fiber.Map{ "into_user_id": empty.ID , "keep_source": true } )
	if status != fiber.StatusOK { t.Fatalf( "%d %v" , status , reply ) }
	if hasDocuments( t , setup.store , empty.ID ) == false { t.Fatal( "the documents did not arrive" ) }
}

// When a later part fails, the documents already written are taken back.
func TestAFailedImportTakesTheDocumentsBack( t *testing.T ) {
	fixture := newAuthFixture( t )
	putDocuments( t , fixture.store , fixture.alice.ID )
	bob , _ := models.CreateUser( fixture.store , "Bob" , models.RoleUser )
	t.Cleanup( models.RegisterUserData( models.UserData{ Name: "broken" , Copy: copyTestNotes ,
		Export: func( tx *db.Tx , user *models.User , out *models.PartWriter ) error { return out.Write( map[ string ]any{ "id": 1 } ) } ,
		Import: func( *db.Tx , *models.User , *models.PartReader , *models.IDMap , models.CopyOptions ) ( models.PartReport , error ) {
			return models.PartReport{} , errors.New( "broken on purpose" )
		} } ) )
	owner := fixture.signIn( t , fixture.owner.ID )
	_ , bundle , _ := exportBundle( t , fixture.app , owner , "" , fixture.alice.ID )
	if status , reply := importBundle( t , fixture.app , owner , "" , bob.ID , "" , bundle ); status != fiber.StatusInternalServerError { t.Fatalf( "%d %v" , status , reply ) }
	if nothingIn( t , fixture.store , bob.ID ) == false { t.Fatal( "a failed import left documents" ) }
	if hasDocuments( t , fixture.store , fixture.alice.ID ) == false { t.Fatal( "a failed import touched the source" ) }
}

// A documents part this app did not write is a bad bundle: a folder before
// its parent, a document twice, a document outside every folder, a lockbox
// for another place, an envelope that is not one.
func TestABadDocumentsPartIsRefused( t *testing.T ) {
	fixture := newAuthFixture( t )
	bob , _ := models.CreateUser( fixture.store , "Bob" , models.RoleUser )
	owner := fixture.signIn( t , fixture.owner.ID )
	putDocuments( t , fixture.store , fixture.alice.ID )
	_ , good , _ := exportBundle( t , fixture.app , owner , "" , fixture.alice.ID )
	names , contents := unpackBundle( t , good )
	lines := bytes.Split( bytes.TrimSpace( contents[ "parts/documents.jsonl" ] ) , []byte( "\n" ) )
	if len( lines ) != 5 { t.Fatalf( "%d lines: %s" , len( lines ) , contents[ "parts/documents.jsonl" ] ) }
	// Documents come sorted by folder id: "plans" before "work".
	keyring , work , plans , q1 , notes := lines[ 0 ] , lines[ 1 ] , lines[ 2 ] , lines[ 3 ] , lines[ 4 ]
	envelope , _ := json.Marshal( testEnvelope( 1 , 3 ) )
	other_lock , _ := json.Marshal( testLock( t , "elsewhere" , 4 ) )
	for label , part := range map[ string ][][]byte{
		"child first":   { keyring , plans , work , notes , q1 },
		"doc twice":     { keyring , work , plans , notes , notes },
		"no folder":     { keyring , work , q1 },
		"keyring last":  { work , plans , notes , q1 , keyring },
		"wrong lockbox": { keyring , bytes.Replace( work , []byte( `\"parent\":\"\"` ) , []byte( `\"parent\":\"x\"` ) , 1 ) , notes },
		"not sealed":    { keyring , work , []byte( `{"doc":{"collection":"work","id":"x","updated_at":1,"body":"aGVsbG8="}}` ) },
		"lock elsewhere": { keyring , []byte( `{"collection":{"id":"work","name":"work","parent":"","position":0,"born":1,"lock":` + string( other_lock ) + `}}` ) },
		"two in one":    { []byte( `{"keyring":"k","doc":{"collection":"work","id":"x","updated_at":1,"body":` + string( envelope ) + `}}` ) },
	} {
		entries := []bundleEntry{}
		for _ , name := range names {
			text := string( contents[ name ] )
			if name == "parts/documents.jsonl" { text = string( bytes.Join( part , []byte( "\n" ) ) ) + "\n" }
			if name == "manifest.json" { text = recount( t , contents[ name ] , "documents" , len( part ) ) }
			entries = append( entries , bundleEntry{ Path: name , Text: &text } )
		}
		status , reply := importBundle( t , fixture.app , owner , "" , bob.ID , "" , packBundle( t , entries ) )
		if status != fiber.StatusBadRequest || reply[ "code" ] != apidoc.CodeBadBundle { t.Fatalf( "%s: %d %v" , label , status , reply ) }
		if nothingIn( t , fixture.store , bob.ID ) == false { t.Fatalf( "%s: a refused bundle left documents" , label ) }
	}
}

// recount is a manifest with part's record count set to records.
func recount( t *testing.T , manifest []byte , part string , records int ) ( text string ) {
	t.Helper()
	parsed := map[ string ]any{}
	if err := json.Unmarshal( manifest , &parsed ); err != nil { t.Fatal( err ) }
	for _ , each := range parsed[ "parts" ].( []any ) {
		if entry := each.( map[ string ]any ); entry[ "name" ] == part { entry[ "records" ] = records }
	}
	out , err := json.Marshal( parsed )
	if err != nil { t.Fatal( err ) }
	text = string( out )
	return
}

// The receiving server's limits hold: documents that do not fit are
// refused, not cut short.
func TestDocumentsAreHeldToTheReceivingLimits( t *testing.T ) {
	fixture := newAuthFixture( t )
	setup := newMoveSetup( t , fixture )
	putDocuments( t , fixture.store , fixture.alice.ID )
	t.Cleanup( func() { docstore.TransferLimits = nil } )
	docstore.TransferLimits = func() docstore.Limits { return docstore.Limits{ MaxDocBytes: 1 << 20 , QuotaBytes: 100 } }
	if status , reply := setup.move( t , fixture.alice.ID , fiber.Map{} ); status != fiber.StatusConflict { t.Fatalf( "%d %v" , status , reply ) }
	docstore.TransferLimits = func() docstore.Limits { return docstore.Limits{ MaxDocBytes: 1 << 20 , MaxDepth: 1 } }
	if status , reply := setup.move( t , fixture.alice.ID , fiber.Map{} ); status != fiber.StatusConflict { t.Fatalf( "%d %v" , status , reply ) }
	if hasDocuments( t , fixture.store , fixture.alice.ID ) == false { t.Fatal( "a refused move touched the source" ) }
}
