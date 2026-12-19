package client

import (
	context "context"
	errors "errors"
	http "net/http"
	testing "testing"
	time "time"
)

// What is sent again and what is not: a request the server turned away always,
// one that may have been carried out only when doing it twice is safe.
func TestRetries( t *testing.T ) {
	old_first , old_longest := firstWait , longestWait
	firstWait , longestWait = time.Millisecond , 2 * time.Second
	t.Cleanup( func() { firstWait , longestWait = old_first , old_longest } )
	encoded , _ := testKey( t )
	sent , status , after := 0 , 0 , ""
	server := fakeServer( t , func( w http.ResponseWriter , r *http.Request ) {
		sent++
		if sent == 1 && status == -1 { panic( http.ErrAbortHandler ) }
		if sent == 1 {
			w.Header().Set( "Retry-After" , after )
			w.WriteHeader( status )
			w.Write( []byte( `{"error":"busy"}` ) )
			return
		}
		w.Write( []byte( `{}` ) )
	} )
	store , _ := New( server.URL , "k" , encoded )
	ctx := context.Background()
	for _ , want := range []struct {
		name   string
		status int
		after  string
		times  int
		call   func() error
	}{
		{ "a delete turned away" , 429 , "" , 2 , func() error { _ , err := store.Delete( ctx , "c" , "a" ); return err } },
		{ "a wait the server asked for" , 503 , "1" , 2 , func() error { _ , err := store.Delete( ctx , "c" , "a" ); return err } },
		{ "a wait too long" , 429 , "3" , 1 , func() error { _ , err := store.Delete( ctx , "c" , "a" ); return err } },
		{ "a lost read" , -1 , "" , 2 , func() error { _ , err := store.Changes( ctx , 0 , 1 ); return err } },
		{ "a lost delete of one version" , 504 , "" , 2 , func() error { _ , err := store.Delete( ctx , "c" , "a" , IfVersion( 3 ) ); return err } },
		{ "a lost delete of any version" , 504 , "" , 1 , func() error { _ , err := store.Delete( ctx , "c" , "a" ); return err } },
		{ "a lost new folder" , -1 , "" , 1 , func() error { return store.call( ctx , http.MethodPost , "/api/collections" , map[ string ]any{ "name": "n" } , nil ) } },
		{ "a lost folder rename" , 502 , "" , 1 , func() error { return store.call( ctx , http.MethodPost , "/api/collections/c" , map[ string ]any{ "if_version": 1 } , nil ) } },
		{ "a lost move" , 502 , "" , 1 , func() error { return store.call( ctx , http.MethodPost , "/api/collections/c/docs/a/move" , map[ string ]any{ "if_version": 1 } , nil ) } },
		{ "a lost batch" , 502 , "" , 1 , func() error { return store.call( ctx , http.MethodPost , "/api/docs/batch" , map[ string ]any{ "ops": []Op{ DeleteOp( "c" , "a" , IfVersion( 1 ) ) , DeleteOp( "c" , "b" ) } } , nil ) } },
		{ "a server error" , 500 , "" , 1 , func() error { _ , err := store.Changes( ctx , 0 , 1 ); return err } },
	} {
		sent , status , after = 0 , want.status , want.after
		started := time.Now()
		err := want.call()
		if sent != want.times || ( err == nil ) != ( want.times == 2 ) { t.Errorf( "%s: sent %d times, want %d (%v)" , want.name , sent , want.times , err ) }
		if want.after == "1" && time.Since( started ) < time.Second { t.Errorf( "%s: did not wait" , want.name ) }
	}
	none , _ := New( server.URL , "k" , encoded , WithRetries( 0 ) )
	sent , status = 0 , 429
	if _ , err := none.Changes( ctx , 0 , 1 ); err == nil || sent != 1 { t.Errorf( "WithRetries( 0 ): %d %v" , sent , err ) }
	firstWait = time.Minute
	sent = 0
	short , cancel := context.WithTimeout( ctx , 50 * time.Millisecond )
	defer cancel()
	if _ , err := store.Changes( short , 0 , 1 ); err == nil || errors.Is( short.Err() , context.DeadlineExceeded ) == false || sent != 1 { t.Errorf( "the context ends the wait: %d %v" , sent , err ) }
}
