package middleware

import (
	io "io"
	net "net"
	http "net/http"
	strings "strings"
	testing "testing"
	time "time"

	fiber "github.com/gofiber/fiber/v3"

	config "github.com/8529398670/E2EEDB/server/config"
)

func bodyLimitApp( secure_cookies bool ) ( app *fiber.App ) {
	settings := config.NewStaticHolder( &config.Config{ SecureCookies: secure_cookies , RateLimitMax: 100 , RateLimitSignInMax: 100 , RateLimitWindow: time.Minute } )
	app = fiber.New( fiber.Config{ BodyLimit: 16 , ErrorHandler: NewErrorHandler( nil , settings ) } )
	app.Use( RequestID() )
	app.Use( SecurityHeaders( settings ) )
	app.Post( "/api/things" , func( c fiber.Ctx ) error { return c.SendStatus( 204 ) } )
	return
}

// A body over the limit is refused before any middleware runs, so the error
// handler has to give that answer what the middleware would have.
func TestABodyOverTheLimitStillCarriesAReferenceAndTheHeaders( t *testing.T ) {
	app := bodyLimitApp( true )
	// app.Test reports a refused body as an error instead of an answer, so
	// this one goes over a real socket.
	listener , err := net.Listen( "tcp" , "127.0.0.1:0" )
	if err != nil { t.Fatal( err ) }
	go app.Listener( listener , fiber.ListenConfig{ DisableStartupMessage: true } )
	defer app.Shutdown()
	response , err := http.Post( "http://" + listener.Addr().String() + "/api/things" , "application/json" , strings.NewReader( strings.Repeat( "x" , 64 ) ) )
	if err != nil { t.Fatal( err ) }
	defer response.Body.Close()
	body , _ := io.ReadAll( response.Body )
	if response.StatusCode != 413 || strings.Contains( string( body ) , `"request body too large"` ) == false {
		t.Fatalf( "%d %s" , response.StatusCode , body )
	}
	if response.Header.Get( "X-Request-ID" ) == "" { t.Error( "no X-Request-ID" ) }
	if response.Header.Get( "Content-Security-Policy" ) == "" || response.Header.Get( "X-Frame-Options" ) != "DENY" { t.Errorf( "security headers: %v" , response.Header ) }
	if response.Header.Get( "X-Robots-Tag" ) != robotsPolicy { t.Errorf( "X-Robots-Tag %q" , response.Header.Get( "X-Robots-Tag" ) ) }
	if response.Header.Get( "Strict-Transport-Security" ) != hstsPolicy { t.Errorf( "HSTS %q" , response.Header.Get( "Strict-Transport-Security" ) ) }
}

// Behind a proxy that ends TLS the server sees plain http, which is where
// helmet would not send HSTS; server.secure_cookies alone decides.
func TestHSTSFollowsSecureCookiesNotTheScheme( t *testing.T ) {
	for _ , secure := range []bool{ true , false } {
		app := bodyLimitApp( secure )
		request , _ := http.NewRequest( http.MethodPost , "/api/things" , nil )
		response , err := app.Test( request )
		if err != nil { t.Fatal( err ) }
		got := response.Header.Get( "Strict-Transport-Security" )
		if secure && got != "max-age=63072000; includeSubDomains" { t.Errorf( "secure cookies on: %q" , got ) }
		if secure == false && got != "" { t.Errorf( "secure cookies off: %q" , got ) }
	}
}
