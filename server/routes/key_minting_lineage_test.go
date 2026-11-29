package routes

import (
	http "net/http"
	strings "strings"
	testing "testing"
	time "time"

	fiber "github.com/gofiber/fiber/v3"

	models "github.com/8529398670/E2EEDB/server/models"
)

// What a key can leave behind, as the portal contract's key minting adds to
// it (webserver skill, security round 3). The template's own tests for a
// key-born session go through its per-key sign-in switch, which E2EEDB left
// out; key_lineage_test.go covers the born session here.

// A session a key's login link opened may do what any session does, except
// what would hand out a way in nothing ties to the key: another key's fresh
// secret, or two-factor.
func TestAKeyBornSessionCannotHandOutUntiedWaysIn( t *testing.T ) {
	fixture := newAuthFixture( t )
	owner := fixture.signIn( t , fixture.owner.ID )
	key := issueKey( t , fixture , fixture.owner , models.RoleAdmin )
	key_id := strings.SplitN( key , "." , 2 )[ 0 ]
	_ , other , err := models.IssueAPIKey( fixture.store , fixture.owner.ID , "ci" , models.RoleAdmin , 0 )
	if err != nil { t.Fatal( err ) }
	minted , _ , err := models.IssueLoginLink( fixture.store , fixture.owner.ID , models.LoginLinkOptions{ MaxUses: 1 , TTL: time.Hour , MintedByKey: key_id } )
	if err != nil { t.Fatal( err ) }
	borrowed := fixture.browser()
	if status , reply := borrowed.post( t , "/api/login" , fiber.Map{ "credential": minted } ); status != fiber.StatusOK { t.Fatalf( "redeem: %d %v" , status , reply ) }

	if status , reply := send( t , borrowed , "/api/keys/" + other.ID + "/rotate" , fiber.Map{} ); status != fiber.StatusForbidden || reply[ "code" ] != "session_only" {
		t.Fatalf( "rotating another key from a key's session: %d %v" , status , reply )
	}
	if status , reply := send( t , borrowed , "/api/account/two-factor/start" , fiber.Map{} ); status != fiber.StatusForbidden {
		t.Fatalf( "two-factor from a key's session: %d %v" , status , reply )
	}
	// The owner's own session still does it.
	if status , reply := send( t , owner , "/api/keys/" + other.ID + "/rotate" , fiber.Map{} ); status != fiber.StatusOK { t.Fatalf( "owner rotating: %d %v" , status , reply ) }
}

// M1: a minted key lived past the key that made it.
func TestAMintedKeyDiesWithItsParent( t *testing.T ) {
	fixture := newAuthFixture( t )
	owner := fixture.signIn( t , fixture.owner.ID )
	parent , stored , err := models.IssueAPIKey( fixture.store , fixture.owner.ID , "portal" , models.RoleAdmin , 24 * time.Hour )
	if err != nil { t.Fatal( err ) }
	if status , reply := send( t , owner , "/api/keys/" + stored.ID + "/mint-keys" , fiber.Map{ "may_mint_keys": true } ); status != fiber.StatusOK { t.Fatalf( "%d %v" , status , reply ) }

	status , reply := fixture.withKey( t , parent , http.MethodPost , "/api/admin/users/" + idText( fixture.alice.ID ) + "/keys" , fiber.Map{ "name": "long" , "role": "user" , "expires_in_days": 365 } )
	if status != fiber.StatusCreated { t.Fatalf( "%d %v" , status , reply ) }
	child_id := reply[ "id" ].( string )
	expires , _ := time.Parse( time.RFC3339Nano , reply[ "expires_at" ].( string ) )
	if expires.After( *stored.ExpiresAt ) { t.Fatalf( "the child expires %v, after its parent's %v" , expires , *stored.ExpiresAt ) }

	// Its account cannot stretch it past the parent either.
	alice := fixture.signIn( t , fixture.alice.ID )
	status , reply = send( t , alice , "/api/keys/" + child_id + "/expiry" , fiber.Map{ "expires_in_days": 0 } )
	if status == fiber.StatusOK {
		child , _ := models.GetAPIKey( fixture.store , child_id )
		if child.ExpiresAt == nil || child.ExpiresAt.After( *stored.ExpiresAt ) { t.Fatalf( "stretched to %v past %v" , child.ExpiresAt , *stored.ExpiresAt ) }
	}
}

// M2: an admin cleared the expiry the owner set on them.
func TestAnAdminCannotChangeTheirOwnExpiry( t *testing.T ) {
	fixture := newAuthFixture( t )
	bob , _ := models.CreateUser( fixture.store , "Bob" , models.RoleAdmin )
	owner := fixture.signIn( t , fixture.owner.ID )
	path := "/api/admin/users/" + idText( bob.ID ) + "/expiry"
	soon := time.Now().Add( 2 * time.Hour ).UTC().Format( time.RFC3339 )
	if status , reply := send( t , owner , path , fiber.Map{ "expires_at": soon } ); status != fiber.StatusOK { t.Fatalf( "owner: %d %v" , status , reply ) }

	admin := fixture.signIn( t , bob.ID )
	if status , reply := send( t , admin , path , fiber.Map{ "expires_at": nil } ); status != fiber.StatusForbidden { t.Fatalf( "an admin cleared their own expiry: %d %v" , status , reply ) }
	key , _ , err := models.IssueAPIKey( fixture.store , bob.ID , "bob's" , models.RoleAdmin , 0 )
	if err != nil { t.Fatal( err ) }
	if status , reply := fixture.withKey( t , key , http.MethodPost , path , fiber.Map{ "expires_at": nil } ); status != fiber.StatusForbidden { t.Fatalf( "with a key: %d %v" , status , reply ) }
	if user , _ := models.GetUser( fixture.store , bob.ID ); user.ExpiresAt == nil { t.Fatal( "the expiry is gone" ) }
}
