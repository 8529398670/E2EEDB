package static

import (
	io "io"
	http "net/http"
	testing "testing"
	fstest "testing/fstest"

	fiber "github.com/gofiber/fiber/v3"
)

// S2: the static handler never serves a dotfile, whatever directory it was
// pointed at. .well-known/ is public by definition and still served.
func TestDotfilesAreNeverServed( t *testing.T ) {
	server , _ := New( fstest.MapFS{
		"index.html":                 { Data: []byte( "index" ) },
		".env":                       { Data: []byte( "SECRET=1" ) },
		".git/config":                { Data: []byte( "[core]" ) },
		"css/.secret.css":            { Data: []byte( "x" ) },
		".well-known/security.txt":   { Data: []byte( "Contact: x" ) },
	} )
	app := fiber.New()
	app.Get( "/*" , server.Handler )
	get := func( path string ) ( status int , body string ) {
		response , err := app.Test( httptestRequest( path ) )
		if err != nil { t.Fatal( err ) }
		raw , _ := io.ReadAll( response.Body )
		status , body = response.StatusCode , string( raw )
		return
	}
	for _ , path := range []string{ "/.env" , "/.git/config" , "/css/.secret.css" , "/%2Eenv" , "/css/../.env" } {
		if status , body := get( path ); status != http.StatusNotFound {
			t.Errorf( "%s: %d %q" , path , status , body )
		}
	}
	if status , body := get( "/.well-known/security.txt" ); status != http.StatusOK || body != "Contact: x" {
		t.Errorf( ".well-known: %d %q" , status , body )
	}
	if status , _ := get( "/" ); status != http.StatusOK { t.Errorf( "index: %d" , status ) }
}

func httptestRequest( path string ) ( request *http.Request ) {
	request , _ = http.NewRequest( http.MethodGet , path , nil )
	return
}

// Each path index.html declares with data-path, and each signed-out reason, is
// answered with index.html; any other path is still a 404. Adding a screen to
// index.html is enough, with no restart.
func TestScreenPathsGetThePage( t *testing.T ) {
	files := fstest.MapFS{ "index.html": { Data: []byte(
		`<section class="view" data-view="users" data-path="/admin/users">` +
		`<section class="card" id="x" data-path="/account/two-factor">` ) } }
	server , _ := New( files )
	app := fiber.New()
	app.Get( "/*" , server.Handler )
	status := func( path string ) ( result int ) {
		response , err := app.Test( httptestRequest( path ) )
		if err != nil { t.Fatal( err ) }
		result = response.StatusCode
		return
	}
	for _ , path := range []string{ "/admin/users" , "/admin/users/" , "/account/two-factor" , "/signed-out/ended" } {
		if got := status( path ); got != http.StatusOK { t.Errorf( "%s: %d, want 200" , path , got ) }
	}
	for _ , path := range []string{ "/admin" , "/admin/users/x" , "/nope" , "/signed-out/other" , "/users" } {
		if got := status( path ); got != http.StatusNotFound { t.Errorf( "%s: %d, want 404" , path , got ) }
	}
	files[ "index.html" ] = &fstest.MapFile{ Data: []byte( `<section class="view" data-view="logs" data-path="/admin/logs">` ) }
	if got := status( "/admin/logs" ); got != http.StatusOK { t.Errorf( "/admin/logs after edit: %d" , got ) }
	if got := status( "/admin/users" ); got != http.StatusNotFound { t.Errorf( "/admin/users after edit: %d" , got ) }
}
