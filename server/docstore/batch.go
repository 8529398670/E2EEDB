package docstore

import (
	sql "database/sql"
	errors "errors"
	slices "slices"
	time "time"
)

// Op is one write or delete in a Batch.
type Op struct {
	Delete     bool
	Collection string
	ID         string
	Body       []byte
	IfVersion  *int64
	// Refused is why the caller already turned this one down (a body that is
	// no envelope, say). It is not tried, and its result carries this.
	Refused error
}

// OpResult is what became of one Op: the document it left, or why it was
// refused.
type OpResult struct {
	Doc Doc
	Err error
}

// errUnapplied undoes an all-or-nothing batch that had a refusal in it.
var errUnapplied = errors.New( "docstore: batch not applied" )

// refusals are the errors that are an answer to one write or delete, not a
// failure of the store.
var refusals = []error{
	ErrNotFound , ErrConflict , ErrTooLarge , ErrQuota , ErrShareQuota ,
	ErrNoCollection , ErrTooMany , ErrShareTooMany , ErrStaleKey , ErrRotating ,
}

func isRefusal( err error ) bool {
	return slices.ContainsFunc( refusals , func( each error ) bool { return errors.Is( err , each ) } )
}

// Batch runs up to a request's worth of writes and deletes in one
// transaction, in order, each checked and answered exactly as Set and Delete
// would: its own condition, the quota as the ones before it left it, and a
// scoped key's folder (limits.Scope). A refused one changes nothing and does
// not stop the rest, unless atomic is set: then one refusal means none of
// them is applied, and applied is false. Every op is still tried, so the
// results name every problem at once.
//
// if_feed, when not "", is the feed the caller synced from: ErrFeedChanged,
// with nothing applied, when the account's is another one now.
//
// Any other error is a failure of the store, and nothing was applied.
func ( store *Store ) Batch( user_id uint64 , ops []Op , if_feed string , atomic bool , limits Limits ) ( results []OpResult , applied bool , err error ) {
	now := time.Now()
	results = make( []OpResult , len( ops ) )
	err = store.write( func( tx *sql.Tx ) ( tx_err error ) {
		if if_feed != "" {
			var feed string
			tx_err = tx.QueryRow( `SELECT feed FROM counters WHERE user_id = ?` , user_id ).Scan( &feed )
			if tx_err != nil && errors.Is( tx_err , sql.ErrNoRows ) == false { return }
			if feed != if_feed { return ErrFeedChanged }
		}
		refused := false
		for index , op := range ops {
			result := &results[ index ]
			if result.Err = op.Refused; result.Err == nil {
				if result.Doc , result.Err , tx_err = tryOp( tx , user_id , op , limits , now ); tx_err != nil { return }
			}
			if result.Err != nil { refused = true }
		}
		if atomic && refused { tx_err = errUnapplied }
		return
	} )
	applied = err == nil
	if errors.Is( err , errUnapplied ) { err = nil }
	return
}

// tryOp runs one op behind a savepoint, so a refusal (which may come after a
// folder was made for the document) leaves nothing of it.
func tryOp( tx *sql.Tx , user_id uint64 , op Op , limits Limits , now time.Time ) ( doc Doc , refused error , err error ) {
	if _ , err = tx.Exec( `SAVEPOINT op` ); err != nil { return }
	if op.Delete {
		doc , refused = deleteOne( tx , user_id , op.Collection , op.ID , op.IfVersion , limits.Scope , now )
	} else {
		doc , refused = setOne( tx , user_id , op.Collection , op.ID , op.Body , op.IfVersion , limits , now )
	}
	if refused != nil {
		if isRefusal( refused ) == false {
			err = refused
			return
		}
		doc = Doc{}
		if _ , err = tx.Exec( `ROLLBACK TO op` ); err != nil { return }
	}
	_ , err = tx.Exec( `RELEASE op` )
	return
}
