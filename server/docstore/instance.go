package docstore

import (
	errors "errors"
	fmt "fmt"
	io "io"
	os "os"
	filepath "path/filepath"

	config "github.com/8529398670/E2EEDB/server/config"
	db "github.com/8529398670/E2EEDB/server/db"
	models "github.com/8529398670/E2EEDB/server/models"
)

// Each instance has its own docs.db, beside its app.db
// (<app dir>/instances/<iid>/docs.db), so one instance's documents are never
// in the same file as another's: account ids are only unique inside an
// instance, and the rows here are keyed by them.

// companionName is the docs.db handle's name among a database's companions.
const companionName = "docstore"

// ErrControl is the document store asked of control.db, which has none:
// documents belong to accounts, and accounts live in instances.
var ErrControl = errors.New( "docstore: control.db has no document store" )

// PathIn is the docs.db in an instance's directory.
func PathIn( dir string ) ( path string ) {
	path = filepath.Join( dir , config.DocsFileName )
	return
}

// For is the document store of the instance whose database is store, opened
// the first time it is asked for and closed when store closes (see
// db.Store.Companion). Never hold it past the request or job that asked.
func For( store *db.Store ) ( docs *Store , err error ) {
	if store.Scope() == models.ControlScope {
		err = ErrControl
		return
	}
	companion , err := store.Companion( companionName , func( dir string ) ( io.Closer , error ) {
		return Open( PathIn( dir ) )
	} )
	if err != nil { return }
	docs = companion.( *Store )
	return
}

// MoveLegacy moves the docs.db a server kept in its app dir before instances
// into the instance its app.db became (instances.MoveLegacy), with any WAL a
// crash left beside it. It runs at start, before the server serves, and does
// nothing when there is no such file. A docs.db in both places is refused
// rather than one being picked: move one aside and start again.
func MoveLegacy( legacy_path string , instance_dir string ) ( moved bool , err error ) {
	if _ , stat_err := os.Stat( legacy_path ); stat_err != nil { return }
	target := PathIn( instance_dir )
	if _ , stat_err := os.Stat( target ); stat_err == nil {
		err = fmt.Errorf( "both %s and %s exist; move one aside and start again" , legacy_path , target )
		return
	}
	if _ , stat_err := os.Stat( instance_dir ); stat_err != nil {
		err = fmt.Errorf( "the instance %s is missing, so %s has nowhere to go: %w" , instance_dir , legacy_path , stat_err )
		return
	}
	// The WAL and shared memory first, and the database last: a cut in
	// between leaves the database where this looks for it next time.
	for _ , suffix := range []string{ "-wal" , "-shm" } {
		if _ , stat_err := os.Stat( legacy_path + suffix ); stat_err != nil { continue }
		if err = os.Rename( legacy_path + suffix , target + suffix ); err != nil { return }
	}
	if err = os.Rename( legacy_path , target ); err != nil { return }
	moved = true
	return
}

// Check opens a docs.db that is not in use, sees that this build can read
// it, and closes it again, leaving no WAL behind. A path with nothing there
// passes: that instance had no documents yet.
func Check( path string ) ( err error ) {
	err = whileClosed( path , func( docs *Store ) error { return docs.Ping() } )
	return
}

// whileClosed runs fn on the docs.db at path, which is not in use, and
// leaves no WAL behind.
func whileClosed( path string , fn func( docs *Store ) error ) ( err error ) {
	if _ , stat_err := os.Stat( path ); stat_err != nil { return }
	docs , err := Open( path )
	if err != nil { return }
	if err = fn( docs ); err != nil {
		docs.Close()
		return
	}
	err = docs.Close()
	os.Remove( path + "-wal" )
	os.Remove( path + "-shm" )
	return
}
