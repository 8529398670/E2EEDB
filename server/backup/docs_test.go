package backup

import (
	json "encoding/json"
	errors "errors"
	os "os"
	filepath "path/filepath"
	testing "testing"
	time "time"

	db "github.com/8529398670/E2EEDB/server/db"
	docstore "github.com/8529398670/E2EEDB/server/docstore"
	encryption "github.com/8529398670/E2EEDB/server/encryption"
	instances "github.com/8529398670/E2EEDB/server/instances"
	models "github.com/8529398670/E2EEDB/server/models"
)

// Each instance's docs.db travels with it: in a backup, an instance export,
// and back again on either restore. A backup from before instances, with
// one docs.db at the top, goes back where that server kept it, for the next
// start to move into the instance with app.db.

func putDoc( t *testing.T , store *db.Store , user_id uint64 , collection string , id string ) {
	t.Helper()
	docs , err := docstore.For( store )
	if err != nil { t.Fatal( err ) }
	body := make( []byte , docstore.EnvelopeMasterMin )
	body[ 0 ] = docstore.EnvelopeMaster
	if _ , err = docs.Set( user_id , collection , id , body , nil , docstore.Limits{ MaxDocBytes: 1024 } ); err != nil { t.Fatal( err ) }
}

func hasDoc( t *testing.T , store *db.Store , user_id uint64 , collection string , id string ) ( found bool ) {
	t.Helper()
	docs , err := docstore.For( store )
	if err != nil { t.Fatal( err ) }
	_ , err = docs.Get( user_id , collection , id )
	if err != nil && errors.Is( err , docstore.ErrNotFound ) == false { t.Fatal( err ) }
	found = err == nil
	return
}

// feedOf is an account's feed id, which every restore has to change.
func feedOf( t *testing.T , store *db.Store , user_id uint64 ) ( feed string ) {
	t.Helper()
	docs , err := docstore.For( store )
	if err != nil { t.Fatal( err ) }
	page , err := docs.Changes( user_id , docstore.ChangesQuery{ Limit: 1 } )
	if err != nil || page.Feed == "" { t.Fatalf( "feed %q: %v" , page.Feed , err ) }
	return page.Feed
}

func TestBackupCarriesEachInstancesDocumentStore( t *testing.T ) {
	cfg := testConfig( t )
	manager := openManager( t , cfg )
	north , north_store , north_release := newInstance( t , manager , "North" )
	south , south_store , south_release := newInstance( t , manager , "South" )
	putDoc( t , north_store , 1 , "notes" , "north" )
	putDoc( t , south_store , 1 , "notes" , "south" )

	feed := feedOf( t , north_store , 1 )

	made , err := Create( manager , cfg , Options{} )
	if err != nil { t.Fatal( err ) }
	if feedOf( t , north_store , 1 ) != feed { t.Fatal( "making a backup changed the feed" ) }
	names := members( t , made.Path )
	for _ , iid := range []string{ north , south } {
		if names[ "instances/" + iid + "/docs.db" ] == false { t.Fatalf( "%s has no docs.db in %v" , iid , names ) }
	}
	if names[ "docs.db" ] { t.Fatal( "a docs.db outside every instance" ) }
	putDoc( t , north_store , 1 , "notes" , "later" )
	north_release()
	south_release()
	manager.Close()

	result , err := Restore( cfg , RestoreOptions{ From: made.Path } )
	if err != nil { t.Fatal( err ) }
	if _ , err = os.Stat( filepath.Join( result.SavedInstances , north , "docs.db" ) ); err != nil { t.Fatalf( "the replaced docs.db was not kept: %v" , err ) }

	reopened := openManager( t , cfg )
	north_store , north_release , err = reopened.Acquire( north )
	if err != nil { t.Fatal( err ) }
	defer north_release()
	south_store , south_release , err = reopened.Acquire( south )
	if err != nil { t.Fatal( err ) }
	defer south_release()
	if hasDoc( t , north_store , 1 , "notes" , "north" ) == false { t.Fatal( "north's document did not come back" ) }
	if hasDoc( t , north_store , 1 , "notes" , "later" ) { t.Fatal( "a document written after the backup survived the restore" ) }
	if feedOf( t , north_store , 1 ) == feed { t.Fatal( "the restore kept the feed" ) }
	if hasDoc( t , north_store , 1 , "notes" , "south" ) || hasDoc( t , south_store , 1 , "notes" , "north" ) {
		t.Fatal( "one instance's documents came back in another" )
	}
	if hasDoc( t , south_store , 1 , "notes" , "south" ) == false { t.Fatal( "south's document did not come back" ) }
}

func TestAnInstanceRestoreBringsBackItsDocumentStore( t *testing.T ) {
	cfg := testConfig( t )
	manager := openManager( t , cfg )
	north , north_store , north_release := newInstance( t , manager , "North" )
	putDoc( t , north_store , 1 , "notes" , "kept" )
	feed := feedOf( t , north_store , 1 )
	exported := exportTo( t , manager , cfg , north , false )
	if members( t , exported )[ "docs.db" ] == false { t.Fatal( "the export has no docs.db" ) }
	putDoc( t , north_store , 1 , "notes" , "later" )
	north_release()

	result , err := RestoreInstance( manager , cfg , InstanceRestoreOptions{ From: exported , IID: north } )
	if err != nil { t.Fatal( err ) }
	if _ , err = os.Stat( filepath.Join( result.Saved , "docs.db" ) ); err != nil { t.Fatalf( "the replaced docs.db was not kept: %v" , err ) }

	store , release , err := manager.Acquire( north )
	if err != nil { t.Fatal( err ) }
	defer release()
	if feedOf( t , store , 1 ) == feed { t.Fatal( "the restore kept the feed" ) }
	if hasDoc( t , store , 1 , "notes" , "kept" ) == false { t.Fatal( "the exported document did not come back" ) }
	if hasDoc( t , store , 1 , "notes" , "later" ) { t.Fatal( "a document written after the export survived the restore" ) }
}

func TestAFormatOneBackupsDocumentStoreFollowsItsDatabase( t *testing.T ) {
	cfg := testConfig( t )
	store , err := db.Open( cfg )
	if err != nil { t.Fatal( err ) }
	if _ , err = models.CreateUser( store , "Owner" , models.RoleAdmin ); err != nil { t.Fatal( err ) }
	legacy , err := models.CreateUser( store , "Legacy" , models.RoleUser )
	if err != nil { t.Fatal( err ) }
	store.Close()
	database , err := os.ReadFile( cfg.DatabasePath )
	if err != nil { t.Fatal( err ) }
	os.Remove( cfg.DatabasePath )

	// The docs.db a server from before instances kept beside app.db.
	old_path := filepath.Join( t.TempDir() , "docs.db" )
	old_docs , err := docstore.Open( old_path )
	if err != nil { t.Fatal( err ) }
	body := make( []byte , docstore.EnvelopeMasterMin )
	body[ 0 ] = docstore.EnvelopeMaster
	if _ , err = old_docs.Set( legacy.ID , "notes" , "old" , body , nil , docstore.Limits{ MaxDocBytes: 1024 } ); err != nil { t.Fatal( err ) }
	old_page , err := old_docs.Changes( legacy.ID , docstore.ChangesQuery{ Limit: 1 } )
	if err != nil { t.Fatal( err ) }
	staged := filepath.Join( t.TempDir() , "docs.db" )
	if err = docstore.Snapshot( old_path , staged ); err != nil { t.Fatal( err ) }
	old_docs.Close()
	docs_bytes , err := os.ReadFile( staged )
	if err != nil { t.Fatal( err ) }

	manifest , _ := json.Marshal( Manifest{ Format: 1 , App: "Test" , CreatedAt: time.Now().UTC() , SchemaVersion: db.LatestSchemaVersion() , EncryptAtRest: true , KeyFingerprint: encryption.KeyFingerprint( cfg.SecretKey ) } )
	source := filepath.Join( t.TempDir() , "format1.tar.gz" )
	writeTarBodies( t , source , map[string][]byte{
		"manifest.json": manifest,
		"app.db":        database,
		"docs.db":       docs_bytes,
	} , []string{ "manifest.json" , "app.db" , "docs.db" } )

	if _ , err = Restore( cfg , RestoreOptions{ From: source } ); err != nil { t.Fatal( err ) }
	if _ , err = os.Stat( cfg.DocsPath ); err != nil { t.Fatalf( "the format 1 docs.db is not where that server kept it: %v" , err ) }

	// What main.go does at start, after instances.Open moved app.db.
	manager := openManager( t , cfg )
	iid , _ := manager.Legacy()
	if iid == "" { t.Fatal( "no instance was moved" ) }
	moved , err := docstore.MoveLegacy( cfg.DocsPath , instances.Dir( cfg.AppDir , iid ) )
	if err != nil || moved == false { t.Fatalf( "moving docs.db: %v %v" , moved , err ) }
	instance_store , release , err := manager.Acquire( iid )
	if err != nil { t.Fatal( err ) }
	defer release()
	if feedOf( t , instance_store , legacy.ID ) == old_page.Feed { t.Fatal( "the restore kept the feed" ) }
	if hasDoc( t , instance_store , legacy.ID , "notes" , "old" ) == false { t.Fatal( "the document did not follow its account into the instance" ) }
}
