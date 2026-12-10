package routes

import (
	bytes "bytes"
	errors "errors"
	os "os"
	filepath "path/filepath"
	strings "strings"
	testing "testing"

	cli "github.com/8529398670/E2EEDB/cli"
	client "github.com/8529398670/E2EEDB/client"
	models "github.com/8529398670/E2EEDB/server/models"
)

// e2eedb get / set / rm against the real routes over real HTTP.

func runCLI( t *testing.T , configPath string , stdin string , arguments ...string ) ( out string , err error ) {
	t.Helper()
	var stdout bytes.Buffer
	err = cli.Run( arguments[ 0 ] , append( []string{ "-config" , configPath } , arguments[ 1: ]... ) , strings.NewReader( stdin ) , &stdout )
	out = stdout.String()
	return
}

func TestCLIGetSetRm( t *testing.T ) {
	fixture := newAuthFixture( t )
	base := serve( t , fixture )
	api_key := issueKey( t , fixture , fixture.alice , models.RoleUser )
	master , _ := client.GenerateKey()
	dir := t.TempDir()
	path := filepath.Join( dir , "client.yaml" )
	yaml := "url: " + base + "\napi_key: " + api_key + "\nmaster_key: " + master + "\n"

	// A config others can read is refused before anything is sent.
	if err := os.WriteFile( path , []byte( yaml ) , 0o644 ); err != nil { t.Fatal( err ) }
	if _ , err := runCLI( t , path , "" , "get" , "notes/todo" ); err == nil || strings.Contains( err.Error() , "chmod 600" ) == false {
		t.Fatalf( "world-readable config: %v" , err )
	}
	os.Chmod( path , 0o600 )

	// Text from an argument, and from stdin byte for byte.
	if _ , err := runCLI( t , path , "" , "set" , "notes/todo" , "buy milk" ); err != nil { t.Fatal( err ) }
	if out , err := runCLI( t , path , "" , "get" , "notes/todo" ); err != nil || out != "buy milk" { t.Fatalf( "get: %q %v" , out , err ) }
	text := "line one\nline two\n"
	if _ , err := runCLI( t , path , text , "set" , "notes/todo" ); err != nil { t.Fatal( err ) }
	if out , err := runCLI( t , path , "" , "get" , "notes/todo" ); err != nil || out != text { t.Fatalf( "get stdin text: %q %v" , out , err ) }

	// The server holds ciphertext.
	stored , err := fixture.handlers.Docs.Get( fixture.alice.ID , "notes" , "todo" )
	if err != nil || containsText( stored.Body , "line one" ) { t.Fatalf( "stored: %v" , err ) }

	// -json stores JSON as it is; get prints it indented.
	if _ , err = runCLI( t , path , "" , "set" , "-json" , "notes/cfg" , `{"a":1}` ); err != nil { t.Fatal( err ) }
	if out , err := runCLI( t , path , "" , "get" , "notes/cfg" ); err != nil || out != "{\n  \"a\": 1\n}\n" { t.Fatalf( "get json: %q %v" , out , err ) }
	if _ , err = runCLI( t , path , "" , "set" , "notes/cfg" , "-json" , `{bad` ); err == nil { t.Fatal( "invalid -json was stored" ) }

	// -if-version 0 refuses to overwrite.
	if _ , err = runCLI( t , path , "" , "set" , "-if-version" , "0" , "notes/todo" , "x" ); errors.Is( err , client.ErrConflict ) == false { t.Fatalf( "if-version 0: %v" , err ) }

	// rm, then get is not found.
	if _ , err = runCLI( t , path , "" , "rm" , "notes/todo" ); err != nil { t.Fatal( err ) }
	if _ , err = runCLI( t , path , "" , "get" , "notes/todo" ); errors.Is( err , client.ErrNotFound ) == false { t.Fatalf( "get after rm: %v" , err ) }

	// Bad addresses never reach the server.
	for _ , address := range []string{ "notes" , "notes/" , "/todo" , "no tes/x" , "a/b/c" } {
		if _ , err = runCLI( t , path , "" , "get" , address ); err == nil { t.Fatalf( "address %q taken" , address ) }
	}

	// The state file remembers rotations, beside the config.
	if _ , err = os.Stat( filepath.Join( dir , "client-state.json" ) ); err != nil { t.Fatalf( "state file: %v" , err ) }
}
