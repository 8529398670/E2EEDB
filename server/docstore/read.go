package docstore

import (
	sql "database/sql"
	errors "errors"
	fmt "fmt"
	fnv "hash/fnv"
)

// Reads that span folders: many documents by name, and where an account (or a
// scoped key's folder) has got to, which is what a live stream watches.

// Place is a document's collection and id.
type Place struct {
	Collection string
	ID         string
}

// GetMany is each place's live document, in order, all from one snapshot;
// found says which are there. One outside scope (a scoped key's folder) is
// not found, as one that does not exist is. max_bytes, when above zero, ends
// the answer early once the bodies add up to that much (it always holds at
// least one place): docs is then shorter than places.
func ( store *Store ) GetMany( user_id uint64 , places []Place , scope *ScopeRoot , max_bytes int ) ( docs []Doc , found []bool , err error ) {
	tx , err := store.read.Begin()
	if err != nil { return }
	defer tx.Rollback()
	inside := map[ string ]bool{}
	used := 0
	for _ , place := range places {
		allowed , asked := inside[ place.Collection ]
		if asked == false {
			scope_err := inScopeTx( tx , user_id , scope , place.Collection )
			if scope_err != nil && errors.Is( scope_err , ErrNoCollection ) == false { return nil , nil , scope_err }
			allowed = scope_err == nil
			inside[ place.Collection ] = allowed
		}
		doc := Doc{ Collection: place.Collection , ID: place.ID }
		live := false
		if allowed {
			var updated int64
			scan_err := tx.QueryRow( `SELECT version , seq , updated_at , size , body FROM docs
				WHERE user_id = ? AND collection = ? AND doc_id = ? AND deleted = 0` ,
				user_id , place.Collection , place.ID ).Scan( &doc.Version , &doc.Seq , &updated , &doc.Size , &doc.Body )
			if scan_err != nil && errors.Is( scan_err , sql.ErrNoRows ) == false { return nil , nil , scan_err }
			live = scan_err == nil
			doc.UpdatedAt = fromMillis( updated )
		}
		if max_bytes > 0 && len( docs ) > 0 && used + doc.Size > max_bytes { return }
		used += doc.Size
		docs = append( docs , doc )
		found = append( found , live )
	}
	return
}

// Newest is the newest change number above since, in root's subtree or (root
// "") in the whole account: since itself when nothing is newer.
func ( store *Store ) Newest( user_id uint64 , root string , since int64 ) ( seq int64 , err error ) {
	statement := `SELECT seq FROM docs WHERE user_id = ? AND seq > ? ORDER BY seq DESC LIMIT 1`
	arguments := []any{ user_id , since }
	if root != "" {
		statement = shareSub + `SELECT seq FROM docs WHERE user_id = ? AND seq > ? AND collection IN ( SELECT id FROM sub ) ORDER BY seq DESC LIMIT 1`
		arguments = append( []any{ user_id , root , user_id } , arguments... )
	}
	err = store.read.QueryRow( statement , arguments... ).Scan( &seq )
	if errors.Is( err , sql.ErrNoRows ) { seq , err = since , nil }
	return
}

// FolderMark is a fingerprint of the folders in root's subtree, or (root "")
// of all of them: another one whenever a folder there was made, renamed,
// moved, deleted, or had its keys changed. It leaves out where root itself
// sits, which a scoped key is not told (routes.scopedCollections).
func ( store *Store ) FolderMark( user_id uint64 , root string ) ( mark uint64 , err error ) {
	statement := `SELECT id , name , parent , position , lock , next_lock FROM collections WHERE user_id = ? ORDER BY id`
	arguments := []any{ user_id }
	if root != "" {
		statement = shareSub + `SELECT id , name , CASE WHEN id = ? THEN '' ELSE parent END , CASE WHEN id = ? THEN 0 ELSE position END , lock , next_lock
			FROM collections WHERE user_id = ? AND id IN ( SELECT id FROM sub ) ORDER BY id`
		arguments = []any{ user_id , root , user_id , root , root , user_id }
	}
	rows , err := store.read.Query( statement , arguments... )
	if err != nil { return }
	defer rows.Close()
	sum := fnv.New64a()
	for rows.Next() {
		var id , name , parent , lock , next_lock string
		var position int
		if err = rows.Scan( &id , &name , &parent , &position , &lock , &next_lock ); err != nil { return }
		fmt.Fprintf( sum , "%q %q %q %d %q %q\n" , id , name , parent , position , lock , next_lock )
	}
	err = rows.Err()
	mark = sum.Sum64()
	return
}

// Feed is the id of the account's run of change numbers (ChangePage.Feed),
// "" before it has one.
func ( store *Store ) Feed( user_id uint64 ) ( feed string , err error ) {
	err = store.read.QueryRow( `SELECT feed FROM counters WHERE user_id = ?` , user_id ).Scan( &feed )
	if errors.Is( err , sql.ErrNoRows ) { err = nil }
	return
}
