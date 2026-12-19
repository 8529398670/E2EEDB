package docstore

import (
	errors "errors"
	path_filepath "path/filepath"
	testing "testing"
	time "time"
)

// A client that lost the answer to a write or a delete sends the same one
// again. What these pin down: that succeeds and writes nothing twice, and
// nothing else that would be a conflict stops being one.

func latest( t *testing.T , store *Store ) ( seq int64 ) {
	t.Helper()
	docs , _ , err := changesOf( store , 1 , 0 , 1000 )
	if err != nil { t.Fatal( err ) }
	for _ , doc := range docs { seq = max( seq , doc.Seq ) }
	return
}

func TestAWriteSentAgainIsTheSameWrite( t *testing.T ) {
	store , _ := open( t )
	body := envelope( 1 , 60 )
	first , err := store.Set( 1 , "notes" , "a" , body , version( 0 ) , limits )
	if err != nil || first.Repeated { t.Fatalf( "first: %+v %v" , first , err ) }
	again , err := store.Set( 1 , "notes" , "a" , body , version( 0 ) , limits )
	if err != nil || again.Repeated == false || again.Version != first.Version || again.Seq != first.Seq || again.UpdatedAt != first.UpdatedAt || again.Size != 60 {
		t.Fatalf( "create again: %+v %v" , again , err )
	}
	second , err := store.Set( 1 , "notes" , "a" , envelope( 2 , 60 ) , version( first.Version ) , limits )
	if err != nil { t.Fatal( err ) }
	if again , err = store.Set( 1 , "notes" , "a" , envelope( 2 , 60 ) , version( first.Version ) , limits ); err != nil || again.Repeated == false || again.Version != second.Version {
		t.Fatalf( "update again: %+v %v" , again , err )
	}
	if latest( t , store ) != second.Seq { t.Fatal( "a repeated write took a change number" ) }

	// Overwritten since: the first body is no longer there.
	if _ , err = store.Set( 1 , "notes" , "a" , body , version( 0 ) , limits ); errors.Is( err , ErrConflict ) == false { t.Fatalf( "overwritten: %v" , err ) }
	// Deleted since.
	if _ , err = store.Delete( 1 , "notes" , "a" , nil , nil ); err != nil { t.Fatal( err ) }
	if _ , err = store.Set( 1 , "notes" , "a" , envelope( 2 , 60 ) , version( first.Version ) , limits ); errors.Is( err , ErrConflict ) == false { t.Fatalf( "deleted: %v" , err ) }
	// No condition: an ordinary write, as ever.
	store.Set( 1 , "notes" , "b" , body , nil , limits )
	if plain , _ := store.Set( 1 , "notes" , "b" , body , nil , limits ); plain.Repeated { t.Fatal( "an unconditional write was taken for a repeat" ) }
	// Another account's identical document says nothing about this one's.
	if _ , err = store.Set( 2 , "notes" , "b" , body , version( 7 ) , limits ); errors.Is( err , ErrConflict ) == false { t.Fatalf( "other account: %v" , err ) }
}

func TestARepeatIsAnsweredWhenTheQuotaIsFull( t *testing.T ) {
	store , _ := open( t )
	if _ , err := store.CreateCollection( 1 , "notes" , CollectionChange{} , limits ); err != nil { t.Fatal( err ) }
	tight := limits
	tight.QuotaBytes = 60
	if _ , err := store.Set( 1 , "notes" , "a" , envelope( 1 , 60 ) , version( 0 ) , tight ); err != nil { t.Fatal( err ) }
	if again , err := store.Set( 1 , "notes" , "a" , envelope( 1 , 60 ) , version( 0 ) , tight ); err != nil || again.Repeated == false { t.Fatalf( "%+v %v" , again , err ) }
}

func TestADeleteSentAgainIsTheSameDelete( t *testing.T ) {
	store , _ := open( t )
	made , _ := store.Set( 1 , "notes" , "a" , envelope( 1 , 60 ) , nil , limits )
	gone , err := store.Delete( 1 , "notes" , "a" , version( made.Version ) , nil )
	if err != nil || gone.Repeated { t.Fatalf( "delete: %+v %v" , gone , err ) }
	again , err := store.Delete( 1 , "notes" , "a" , version( made.Version ) , nil )
	if err != nil || again.Repeated == false || again.Deleted == false || again.Version != gone.Version || again.Seq != gone.Seq { t.Fatalf( "again: %+v %v" , again , err ) }
	// Another version's delete, or one with no condition, is not this one.
	if _ , err = store.Delete( 1 , "notes" , "a" , version( made.Version + 1 ) , nil ); errors.Is( err , ErrNotFound ) == false { t.Fatalf( "other version: %v" , err ) }
	if _ , err = store.Delete( 1 , "notes" , "a" , nil , nil ); errors.Is( err , ErrNotFound ) == false { t.Fatalf( "no version: %v" , err ) }
	// Brought back since: a conflict.
	back , _ := store.Set( 1 , "notes" , "a" , envelope( 2 , 60 ) , version( 0 ) , limits )
	if _ , err = store.Delete( 1 , "notes" , "a" , version( made.Version ) , nil ); errors.Is( err , ErrConflict ) == false { t.Fatalf( "brought back: %v" , err ) }
	// Purged: there is nothing left to tell it by.
	store.Delete( 1 , "notes" , "a" , version( back.Version ) , nil )
	if _ , err = store.Sweep( time.Now().Add( 48 * time.Hour ) , 1 , 0 , func( uint64 ) bool { return true } ); err != nil { t.Fatal( err ) }
	if _ , err = store.Delete( 1 , "notes" , "a" , version( back.Version ) , nil ); errors.Is( err , ErrNotFound ) == false { t.Fatalf( "purged: %v" , err ) }
}

// A document someone moved is still alive: a delete waiting in another
// client's queue must not be told it worked.
func TestAMoveIsNotTheDeleteSentAgain( t *testing.T ) {
	store , _ := open( t )
	made , _ := store.Set( 1 , "notes" , "a" , envelope( 1 , 60 ) , nil , limits )
	store.Set( 1 , "other" , "x" , envelope( 1 , 60 ) , nil , limits )
	if _ , _ , err := store.MoveDoc( 1 , "notes" , "a" , "other" , "a" , envelope( 2 , 60 ) , nil , limits ); err != nil { t.Fatal( err ) }
	if _ , err := store.Delete( 1 , "notes" , "a" , version( made.Version ) , nil ); errors.Is( err , ErrNotFound ) == false { t.Fatalf( "moved away: %v" , err ) }
	// Written there again and really deleted, it counts again.
	back , _ := store.Set( 1 , "notes" , "a" , envelope( 3 , 60 ) , version( 0 ) , limits )
	store.Delete( 1 , "notes" , "a" , version( back.Version ) , nil )
	if again , err := store.Delete( 1 , "notes" , "a" , version( back.Version ) , nil ); err != nil || again.Repeated == false { t.Fatalf( "after the move: %+v %v" , again , err ) }
}

// A write that landed before a rotation is still answered as landed until
// its document is sealed again; after that it is stale_key.
func TestARepeatAcrossARotation( t *testing.T ) {
	store , _ := open( t )
	if _ , err := store.CreateCollection( 1 , "S" , CollectionChange{ Lock: name( shapedLock( "" , 1 ) ) } , limits ); err != nil { t.Fatal( err ) }
	made , err := store.Set( 1 , "S" , "a" , sealedWith( 1 ) , version( 0 ) , limits )
	if err != nil { t.Fatal( err ) }
	if _ , err = store.StageRotation( 1 , "S" , map[ string ]string{ "S": shapedLock( "" , 2 ) } ); err != nil { t.Fatal( err ) }
	if again , err := store.Set( 1 , "S" , "a" , sealedWith( 1 ) , version( 0 ) , limits ); err != nil || again.Repeated == false { t.Fatalf( "before the reseal: %+v %v" , again , err ) }
	if _ , err = store.Set( 1 , "S" , "a" , sealedWith( 2 ) , version( made.Version ) , limits ); err != nil { t.Fatal( err ) }
	if _ , err = store.Set( 1 , "S" , "a" , sealedWith( 1 ) , version( 0 ) , limits ); errors.Is( err , ErrStaleKey ) == false { t.Fatalf( "after the reseal: %v" , err ) }
}

func feedOf( t *testing.T , store *Store , user_id uint64 ) ( feed string ) {
	t.Helper()
	page , err := store.Changes( user_id , ChangesQuery{ Limit: 1 } )
	if err != nil || len( page.Feed ) != 32 { t.Fatalf( "feed %q: %v" , page.Feed , err ) }
	return page.Feed
}

func TestFeedIsStableUntilFreshFeeds( t *testing.T ) {
	path := path_filepath.Join( t.TempDir() , "docs.db" )
	store , err := Open( path )
	if err != nil { t.Fatal( err ) }
	one := feedOf( t , store , 1 )
	made , _ := store.Set( 1 , "notes" , "a" , envelope( 1 , 60 ) , nil , limits )
	store.Set( 2 , "notes" , "a" , envelope( 1 , 60 ) , nil , limits )
	two := feedOf( t , store , 2 )
	if one == two || feedOf( t , store , 1 ) != one { t.Fatal( "a feed is one account's, and stays" ) }
	if _ , err = store.Changes( 1 , ChangesQuery{ Since: made.Seq , Limit: 1 } ); err != nil { t.Fatalf( "up to date: %v" , err ) }
	if _ , err = store.Changes( 1 , ChangesQuery{ Since: made.Seq + 1 , Limit: 1 } ); errors.Is( err , ErrSyncExpired ) == false { t.Fatalf( "ahead of the account: %v" , err ) }
	store.Close()
	if store , err = Open( path ); err != nil { t.Fatal( err ) }
	if feedOf( t , store , 1 ) != one { t.Fatal( "a restart changed the feed" ) }
	store.Close()
	if err = FreshFeeds( path ); err != nil { t.Fatal( err ) }
	if store , err = Open( path ); err != nil { t.Fatal( err ) }
	defer store.Close()
	fresh_one , fresh_two := feedOf( t , store , 1 ) , feedOf( t , store , 2 )
	if fresh_one == one || fresh_two == two || fresh_one == fresh_two { t.Fatal( "FreshFeeds left a feed as it was" ) }
	if err = FreshFeeds( path + ".none" ); err != nil { t.Fatalf( "no docs.db: %v" , err ) }
}

func TestChangesWithBodiesStopAtTheByteBudget( t *testing.T ) {
	store , _ := open( t )
	for _ , id := range []string{ "a" , "b" , "c" , "d" } { store.Set( 1 , "notes" , id , envelope( id[ 0 ] , 100 ) , nil , limits ) }
	store.Delete( 1 , "notes" , "b" , nil , nil )
	since , seen := int64( 0 ) , ""
	for pages := 1 ; ; pages++ {
		page , err := store.Changes( 1 , ChangesQuery{ Since: since , Limit: 10 , Bodies: true , MaxBytes: 150 } )
		if err != nil { t.Fatal( err ) }
		used := 0
		for _ , doc := range page.Docs {
			seen += doc.ID
			used += len( doc.Body )
			if doc.Deleted != ( doc.Body == nil ) || ( doc.Body != nil && doc.Body[ 1 ] != doc.ID[ 0 ] ) { t.Fatalf( "body of %+v" , doc ) }
			since = doc.Seq
		}
		if len( page.Docs ) == 0 || used > 150 { t.Fatalf( "page %d: %d documents, %d bytes" , pages , len( page.Docs ) , used ) }
		if page.More == false { break }
	}
	if seen != "acdb" { t.Fatalf( "saw %s" , seen ) }
	// One document over the budget still comes through.
	page , _ := store.Changes( 1 , ChangesQuery{ Limit: 10 , Bodies: true , MaxBytes: 1 } )
	if len( page.Docs ) != 1 || page.More == false { t.Fatalf( "over budget: %+v" , page ) }
}

func set( collection string , id string , body []byte , if_version *int64 ) Op { return Op{ Collection: collection , ID: id , Body: body , IfVersion: if_version } }
func remove( collection string , id string , if_version *int64 ) Op { return Op{ Delete: true , Collection: collection , ID: id , IfVersion: if_version } }

func TestBatchEachStandsAlone( t *testing.T ) {
	store , _ := open( t )
	old , _ := store.Set( 1 , "notes" , "old" , envelope( 1 , 60 ) , nil , limits )
	bad := errors.New( "caller said no" )
	ops := []Op{
		set( "notes" , "new" , envelope( 2 , 60 ) , version( 0 ) ),
		set( "notes" , "old" , envelope( 3 , 60 ) , version( 99 ) ),
		{ Collection: "notes" , ID: "bad" , Refused: bad },
		set( "made" , "big" , envelope( 4 , 5000 ) , nil ),
		remove( "notes" , "old" , version( old.Version ) ),
		remove( "notes" , "none" , nil ),
	}
	results , applied , err := store.Batch( 1 , ops , "" , false , limits )
	if err != nil || applied == false { t.Fatalf( "%v %v" , applied , err ) }
	for index , want := range []error{ nil , ErrConflict , bad , ErrTooLarge , nil , ErrNotFound } {
		if errors.Is( results[ index ].Err , want ) == false { t.Errorf( "op %d: %v, want %v" , index , results[ index ].Err , want ) }
	}
	if _ , err = store.GetCollection( 1 , "made" ); errors.Is( err , ErrNoCollection ) == false { t.Fatalf( "a refused write left its folder: %v" , err ) }
	checkTotals( t , store )

	// Sent again whole: what landed is repeated.
	results , _ , err = store.Batch( 1 , ops , "" , false , limits )
	if err != nil || results[ 0 ].Doc.Repeated == false || results[ 4 ].Doc.Repeated == false { t.Fatalf( "again: %+v %v" , results , err ) }
}

func TestBatchAllOrNothing( t *testing.T ) {
	store , _ := open( t )
	store.Set( 1 , "notes" , "old" , envelope( 1 , 60 ) , nil , limits )
	before := latest( t , store )
	results , applied , err := store.Batch( 1 , []Op{
		set( "notes" , "new" , envelope( 2 , 60 ) , version( 0 ) ),
		set( "notes" , "old" , envelope( 3 , 60 ) , version( 99 ) ),
		remove( "notes" , "none" , nil ),
	} , "" , true , limits )
	if err != nil || applied { t.Fatalf( "%v %v" , applied , err ) }
	if results[ 0 ].Err != nil || errors.Is( results[ 1 ].Err , ErrConflict ) == false || errors.Is( results[ 2 ].Err , ErrNotFound ) == false { t.Fatalf( "%+v" , results ) }
	if _ , err = store.Get( 1 , "notes" , "new" ); errors.Is( err , ErrNotFound ) == false || latest( t , store ) != before { t.Fatalf( "something was applied: %v" , err ) }
	if _ , applied , err = store.Batch( 1 , []Op{ set( "notes" , "new" , envelope( 2 , 60 ) , version( 0 ) ) , remove( "notes" , "old" , nil ) } , "" , true , limits ); err != nil || applied == false { t.Fatalf( "%v %v" , applied , err ) }
	checkTotals( t , store )
}

func TestBatchCountsTheQuotaInOrder( t *testing.T ) {
	store , _ := open( t )
	tight := limits
	tight.QuotaBytes = 700
	store.Set( 1 , "notes" , "old" , envelope( 1 , 500 ) , nil , tight )
	results , _ , err := store.Batch( 1 , []Op{
		set( "notes" , "early" , envelope( 2 , 400 ) , nil ),
		remove( "notes" , "old" , nil ),
		set( "notes" , "late" , envelope( 3 , 400 ) , nil ),
		set( "notes" , "over" , envelope( 4 , 400 ) , nil ),
	} , "" , false , tight )
	if err != nil { t.Fatal( err ) }
	if errors.Is( results[ 0 ].Err , ErrQuota ) == false || results[ 1 ].Err != nil || results[ 2 ].Err != nil || errors.Is( results[ 3 ].Err , ErrQuota ) == false { t.Fatalf( "%+v" , results ) }
}

func TestBatchFeedScopeAndRotation( t *testing.T ) {
	store , _ := open( t )
	for _ , id := range []string{ "S" , "P" } {
		if _ , err := store.CreateCollection( 1 , id , CollectionChange{ Lock: name( shapedLock( "" , 1 ) ) } , limits ); err != nil { t.Fatal( err ) }
	}
	kept , _ := store.Set( 1 , "P" , "a" , sealedWith( 1 ) , version( 0 ) , limits )
	ops := []Op{ set( "S" , "a" , sealedWith( 1 ) , version( 0 ) ) }
	if _ , applied , err := store.Batch( 1 , ops , "another" , false , limits ); errors.Is( err , ErrFeedChanged ) == false || applied { t.Fatalf( "other feed: %v %v" , applied , err ) }
	if _ , err := store.Get( 1 , "S" , "a" ); errors.Is( err , ErrNotFound ) == false { t.Fatal( "applied under another feed" ) }
	if _ , _ , err := store.Batch( 1 , ops , feedOf( t , store , 1 ) , false , limits ); err != nil { t.Fatalf( "its own feed: %v" , err ) }

	root , _ := store.GetCollection( 1 , "S" )
	scoped := limits
	scoped.Share , scoped.NoAutoCreate , scoped.Scope = "S" , true , &ScopeRoot{ Root: "S" , Born: root.Born }
	results , _ , err := store.Batch( 1 , []Op{
		set( "S" , "b" , sealedWith( 1 ) , nil ),
		set( "P" , "a" , sealedWith( 1 ) , version( 0 ) ),
		remove( "P" , "a" , version( kept.Version ) ),
		set( "fresh" , "a" , sealedWith( 1 ) , nil ),
	} , "" , false , scoped )
	if err != nil || results[ 0 ].Err != nil { t.Fatalf( "in scope: %+v %v" , results , err ) }
	for _ , result := range results[ 1: ] {
		if errors.Is( result.Err , ErrNoCollection ) == false { t.Fatalf( "outside the scope: %+v" , result ) }
	}

	store.StageRotation( 1 , "S" , map[ string ]string{ "S": shapedLock( "" , 2 ) } )
	results , _ , err = store.Batch( 1 , []Op{ set( "S" , "c" , sealedWith( 1 ) , nil ) , set( "S" , "d" , sealedWith( 2 ) , nil ) } , "" , false , limits )
	if err != nil || errors.Is( results[ 0 ].Err , ErrStaleKey ) == false || results[ 1 ].Err != nil { t.Fatalf( "rotating: %+v %v" , results , err ) }
}
