package docstore

import (
	errors "errors"
	os "os"
	filepath "path/filepath"
	strings "strings"
	testing "testing"

	db "github.com/8529398670/E2EEDB/server/db"
	models "github.com/8529398670/E2EEDB/server/models"
)

func openScoped( t *testing.T , dir string , scope string ) ( store *db.Store ) {
	t.Helper()
	store , err := db.OpenPath( filepath.Join( dir , "app.db" ) , strings.Repeat( "ab" , 32 ) , true )
	if err != nil { t.Fatal( err ) }
	store.SetScope( scope )
	return
}

// Each instance's database has its own docs.db beside it, closed with it.
func TestEachInstanceHasItsOwnDocumentStore( t *testing.T ) {
	a_dir , b_dir := t.TempDir() , t.TempDir()
	a , b := openScoped( t , a_dir , "aaaaaaaaaaaa" ) , openScoped( t , b_dir , "bbbbbbbbbbbb" )
	defer b.Close()
	a_docs , err := For( a )
	if err != nil { t.Fatal( err ) }
	again , _ := For( a )
	if again != a_docs { t.Fatal( "a second For opened a second handle" ) }
	b_docs , err := For( b )
	if err != nil { t.Fatal( err ) }
	body := make( []byte , EnvelopeMasterMin )
	body[ 0 ] = EnvelopeMaster
	if _ , err = a_docs.Set( 1 , "notes" , "a" , body , nil , Limits{ MaxDocBytes: 1024 } ); err != nil { t.Fatal( err ) }
	if _ , err = b_docs.Get( 1 , "notes" , "a" ); errors.Is( err , ErrNotFound ) == false { t.Fatalf( "account 1 of B sees account 1 of A: %v" , err ) }
	if _ , err = os.Stat( PathIn( a_dir ) ); err != nil { t.Fatalf( "docs.db is not beside app.db: %v" , err ) }

	if err = a.Close(); err != nil { t.Fatal( err ) }
	if a_docs.Ping() == nil { t.Fatal( "docs.db is still open after its instance closed" ) }
	if _ , err = For( a ); errors.Is( err , db.ErrClosed ) == false { t.Fatalf( "For on a closed database: %v" , err ) }
}

func TestControlHasNoDocumentStore( t *testing.T ) {
	dir := t.TempDir()
	control := openScoped( t , dir , models.ControlScope )
	defer control.Close()
	if _ , err := For( control ); errors.Is( err , ErrControl ) == false { t.Fatalf( "control.db: %v" , err ) }
	if _ , err := os.Stat( PathIn( dir ) ); err == nil { t.Fatal( "a docs.db was made beside control.db" ) }
}

func TestMoveLegacyFollowsItsDatabase( t *testing.T ) {
	app_dir := t.TempDir()
	legacy := filepath.Join( app_dir , "docs.db" )
	instance_dir := filepath.Join( app_dir , "instances" , "aaaaaaaaaaaa" )
	if err := os.MkdirAll( instance_dir , 0o700 ); err != nil { t.Fatal( err ) }

	if moved , err := MoveLegacy( legacy , instance_dir ); moved || err != nil { t.Fatalf( "nothing to move: %v %v" , moved , err ) }

	docs , err := Open( legacy )
	if err != nil { t.Fatal( err ) }
	docs.Close()
	if moved , err := MoveLegacy( legacy , instance_dir ); moved == false || err != nil { t.Fatalf( "move: %v %v" , moved , err ) }
	if _ , err = os.Stat( PathIn( instance_dir ) ); err != nil { t.Fatal( err ) }
	if _ , err = os.Stat( legacy ); err == nil { t.Fatal( "the old docs.db is still there" ) }

	// One in both places is refused, not picked between.
	if docs , err = Open( legacy ); err != nil { t.Fatal( err ) }
	docs.Close()
	if _ , err = MoveLegacy( legacy , instance_dir ); err == nil { t.Fatal( "a docs.db in both places was not refused" ) }
}
