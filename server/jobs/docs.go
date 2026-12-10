package jobs

import (
	errors "errors"
	fmt "fmt"
	os "os"
	time "time"

	config "github.com/8529398670/E2EEDB/server/config"
	db "github.com/8529398670/E2EEDB/server/db"
	docstore "github.com/8529398670/E2EEDB/server/docstore"
	instances "github.com/8529398670/E2EEDB/server/instances"
	models "github.com/8529398670/E2EEDB/server/models"
)

// Docs registers the document store's hourly sweep: tombstones past
// docs.tombstone_days, and the documents of accounts that have been deleted.
// It runs once in each active instance, on that instance's own docs.db and
// accounts (PerScope); control.db has no documents. See docstore.Sweep.
func Docs( registry *Registry , manager *instances.Manager , settings *config.Holder ) {
	registry.Register( "docs" , housekeepingInterval , PerScope( manager , func( store *db.Store ) Func {
		return sweepDocs( store , settings )
	} ) )
}

func sweepDocs( store *db.Store , settings *config.Holder ) ( run Func ) {
	run = func() ( note string , err error ) {
		if store.Scope() == models.ControlScope { return }
		// An instance nobody has written a document in yet has nothing to
		// sweep, and opening its store would only make an empty one.
		if _ , stat_err := os.Stat( docstore.PathIn( store.Dir() ) ); stat_err != nil { return }
		docs , err := docstore.For( store )
		if err != nil { return }
		limits := settings.Get().Docs.Limits()
		exists := func( user_id uint64 ) bool {
			_ , get_err := models.GetUser( store , user_id )
			// Only a definite "no such user" removes anything: a read that
			// failed for another reason keeps the documents for next time.
			return errors.Is( get_err , db.ErrNotFound ) == false
		}
		swept , err := docs.Sweep( time.Now() , limits.TombstoneDays , limits.MaxTombstones , exists )
		note = fmt.Sprintf( "purged %d tombstones, cleared %d deleted accounts" , swept.Tombstones , swept.Accounts )
		return
	}
	return
}
