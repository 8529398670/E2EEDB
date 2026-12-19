package routes

import (
	http "net/http"
	testing "testing"
	time "time"

	fiber "github.com/gofiber/fiber/v3"

	config "github.com/8529398670/E2EEDB/server/config"
	middleware "github.com/8529398670/E2EEDB/server/middleware"
	models "github.com/8529398670/E2EEDB/server/models"
)

// middleware.RateLimit in front of the real credential check: a good key has
// its own budget, and everything else shares the address's (every request in
// these tests comes from one address).

func limitedFixture( t *testing.T , per_address int , per_key int ) ( fixture *authFixture ) {
	t.Helper()
	fixture = newAuthFixture( t )
	fixture.cfg.RateLimitMax , fixture.cfg.RateLimitKeyMax , fixture.cfg.RateLimitSignInMax , fixture.cfg.RateLimitWindow = per_address , per_key , 100 , time.Minute
	app := fiber.New()
	app.Use( middleware.RateLimit( config.NewStaticHolder( fixture.cfg ) , nil ) )
	fixture.handlers.Register( app )
	fixture.app = app
	return
}

// until429 is how many requests with key got through before one was refused.
func until429( t *testing.T , fixture *authFixture , key string , most int ) ( through int ) {
	t.Helper()
	for ; through < most ; through++ {
		if status , _ := fixture.withKey( t , key , http.MethodGet , "/api/changes" , nil ); status == 429 { return }
	}
	return
}

func TestEachKeyHasItsOwnBudget( t *testing.T ) {
	fixture := limitedFixture( t , 3 , 10 )
	one , two := issueKey( t , fixture , fixture.alice , models.RoleUser ) , issueKey( t , fixture , fixture.alice , models.RoleUser )
	// The first request of each is the address's; the next ten the key's.
	if through := until429( t , fixture , one , 50 ); through != 11 { t.Fatalf( "key one: %d requests" , through ) }
	if through := until429( t , fixture , two , 50 ); through != 11 { t.Fatalf( "key two: %d requests" , through ) }
	// One of the address's three is left for everyone else, and being over
	// its own budget does not send a key back to the address's.
	if through := until429( t , fixture , "nonsense" , 50 ); through != 1 { t.Fatalf( "bad key: %d requests" , through ) }
	if status , _ := fixture.withKey( t , one , http.MethodGet , "/api/changes" , nil ); status != 429 { t.Fatalf( "key one again: %d" , status ) }
	// The setting is read on every request.
	fixture.cfg.RateLimitKeyMax = 20
	if through := until429( t , fixture , one , 50 ); through == 0 { t.Fatal( "a raised limit did not apply" ) }
}

func TestGuessingAtKeysIsHeldToTheAddress( t *testing.T ) {
	fixture := limitedFixture( t , 5 , 100 )
	good := issueKey( t , fixture , fixture.alice , models.RoleUser )
	fixture.withKey( t , good , http.MethodGet , "/api/changes" , nil )
	through := 0
	for n := 0 ; n < 30 ; n++ {
		if status , _ := fixture.withKey( t , good + string( rune( 'a' + n % 26 ) ) , http.MethodGet , "/api/changes" , nil ); status != 429 { through++ }
	}
	if through != 4 { t.Fatalf( "%d guesses got through" , through ) }
	// The good key is not locked out by them.
	if status , _ := fixture.withKey( t , good , http.MethodGet , "/api/changes" , nil ); status != 200 { t.Fatalf( "good key: %d" , status ) }
}

func TestARevokedKeyLosesItsBudget( t *testing.T ) {
	fixture := limitedFixture( t , 4 , 100 )
	key := issueKey( t , fixture , fixture.alice , models.RoleUser )
	for n := 0 ; n < 10 ; n++ {
		if status , _ := fixture.withKey( t , key , http.MethodGet , "/api/changes" , nil ); status != 200 { t.Fatalf( "request %d: %d" , n , status ) }
	}
	if err := models.RevokeAPIKey( fixture.store , credentialID( key ) ); err != nil { t.Fatal( err ) }
	// The refusal that finds it out, then what the address has left.
	if through := until429( t , fixture , key , 50 ); through != 4 { t.Fatalf( "%d requests after it was revoked" , through ) }
}
