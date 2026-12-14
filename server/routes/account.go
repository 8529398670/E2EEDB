package routes

import (
	errors "errors"
	time "time"

	fiber "github.com/gofiber/fiber/v3"

	apidoc "github.com/8529398670/E2EEDB/server/apidoc"
	logs "github.com/8529398670/E2EEDB/server/logs"
	models "github.com/8529398670/E2EEDB/server/models"
	security "github.com/8529398670/E2EEDB/server/security"
)

// meReply is GetMe's answer: who is asking, and what the page needs to know
// before it draws anything.
// meViewing is the view link a session came through.
// Label is sent only when the link shows its banner: the label is the
// link maker's note, not the visitor's.
type meViewing struct {
	LinkID     string `json:"link_id"`
	Label      string `json:"label"`
	ShowBanner bool   `json:"show_banner"`
}

type meReply struct {
	Authenticated      bool                  `json:"authenticated"`
	ID                 uint64                `json:"id"`
	DisplayName        string                `json:"display_name"`
	Role               string                `json:"role" jsonschema:"enum=instance_admin,enum=admin,enum=user,enum=viewer" jsonschema_description:"The effective role: never higher than an API key's own. A viewer may read, and change nothing."`
	AccountRole        string                `json:"account_role" jsonschema:"enum=instance_admin,enum=admin,enum=user,enum=viewer"`
	Scope              string                `json:"scope" jsonschema_description:"c for the owner's control session, else the id of the instance this credential belongs to."`
	Instance           *meInstance           `json:"instance,omitempty" jsonschema_description:"The instance this credential belongs to. Absent in control."`
	Contract           int                   `json:"contract" jsonschema_description:"Which version of the portal contract this app speaks: the Portal contract section of the webserver skills' SKILL.md."`
	Capabilities       []string              `json:"capabilities" jsonschema_description:"The optional parts of that contract this app has on now: viewer_role, account_expiry, key_minting, invite_links, service_accounts, key_grants, error_codes, key_rotation, admin_sessions, owner_sign_in, user_theme, instances, user_data_copy, user_data_mirror, account_transfer, account_move."`
	MayMintKeys        bool                  `json:"may_mint_keys,omitempty" jsonschema_description:"API keys only: whether this key may make keys for other accounts." jsonschema_extras:"x-feature=api_keys"`
	IsOwner            bool                  `json:"is_owner"`
	Owner              bool                  `json:"owner" jsonschema_description:"Whether this is the owner's account: the same as is_owner, under portal contract v3's name."`
	Kind               string                `json:"kind" jsonschema:"enum=person,enum=service,enum=owner" jsonschema_description:"person, or service for an account that only has API keys and is never signed into (ProjectPortal's own)."`
	Maintenance        string                `json:"maintenance" jsonschema:"enum=none,enum=read_only,enum=full" jsonschema_extras:"x-feature=maintenance"`
	TwoFactor          bool                  `json:"two_factor" jsonschema_extras:"x-feature=two_factor"`
	TwoFactorEnabled   bool                  `json:"two_factor_enabled" jsonschema_extras:"x-feature=two_factor"`
	Auth               string                `json:"auth"`
	APIKeysEnabled     bool                  `json:"api_keys_enabled" jsonschema_extras:"x-feature=api_keys"`
	LogsEnabled        bool                  `json:"logs_enabled" jsonschema_extras:"x-feature=logs"`
	LogsUIClicks       bool                  `json:"logs_ui_clicks" jsonschema_extras:"x-feature=logs"`
	CSRFToken          string                `json:"csrf_token,omitempty" jsonschema_description:"Browser sessions only."`
	Viewing            *meViewing            `json:"viewing,omitempty" jsonschema_description:"Only for a browser opened through a view link: this account is being shown read-only to whoever holds the link."`
	APIKeyID           string                `json:"api_key_id,omitempty" jsonschema_description:"API keys only." jsonschema_extras:"x-feature=api_keys"`
	APIKeyName         string                `json:"api_key_name,omitempty" jsonschema_description:"API keys only." jsonschema_extras:"x-feature=api_keys"`
	Key                meKey                 `json:"key,omitzero" jsonschema_description:"API keys only: what this key may do." jsonschema_extras:"x-feature=api_keys"`
	Version            string                `json:"version" jsonschema_description:"The running build. dev when none was stamped."`
	Skill              string                `json:"skill,omitempty" jsonschema_description:"The webserver skill this app was scaffolded from (go-webserver or python-webserver), from its .skill-origin.yaml. Absent when that is not known."`
	SkillCommit        string                `json:"skill_commit,omitempty" jsonschema_description:"The skill's commit this app was scaffolded from or last upgraded to, from its .skill-origin.yaml. Absent when that is not known."`
	Announcement       string                `json:"announcement" jsonschema_description:"server.announcement. Empty when there is none."`
	Repo               string                `json:"repo" jsonschema_description:"app.repo without a trailing / or .git: where the source lives. Empty when it is not set."`
	Description        string                `json:"description" jsonschema_description:"app.description. Empty when there is none."`
	ShowAbout          bool                  `json:"show_about" jsonschema_description:"app.show_about: whether the menu has About." jsonschema_extras:"x-feature=about"`
	OpenapiURL         string                `json:"openapi_url" jsonschema_description:"Where to read this API's reference: config/api.json in app.repo, or /api/api.json when there is no repo." jsonschema_extras:"x-feature=openapi"`
	APIDocURL          string                `json:"api_doc_url" jsonschema_description:"Where to read the API reference as a page for people: config/api.md in app.repo, or /docs/api when there is no repo." jsonschema_extras:"x-feature=openapi"`
	Shortcuts          map[string]string     `json:"shortcuts" jsonschema_description:"The keyboard shortcuts you changed, by action. Mod is Cmd on a Mac and Ctrl elsewhere." jsonschema_extras:"x-feature=shortcuts"`
	Themes             []models.Theme        `json:"themes" jsonschema:"nullable" jsonschema_description:"Your themes (see the Theme schema): your own list, else the app's defaults, else null for the built-in ones." jsonschema_extras:"x-feature=appearance"`
	ThemesCustom       bool                  `json:"themes_custom" jsonschema_description:"Whether you have your own list rather than following the defaults." jsonschema_extras:"x-feature=appearance"`
	ThemeID            string                `json:"theme_id" jsonschema_description:"The theme you use. Empty: the first." jsonschema_extras:"x-feature=appearance"`
	LoginLink          *models.LoginLinkInfo `json:"login_link" jsonschema_description:"Your own live login link, or null."`
}

func ( meReply ) APIName() ( name string ) { name = "Me"; return }

// meKey is what /api/me says about the calling key, so an outside tool knows
// before it clicks whether the key can make keys, and when it stops working.
// meInstance is the instance a credential belongs to.
type meInstance struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty" jsonschema_description:"The owner's name for it: for the owner only."`
}

type meKey struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Role        string    `json:"role" jsonschema:"enum=admin,enum=user,enum=viewer" jsonschema_description:"The key's own role. The role it acts with is the lower of this and the account's."`
	MayMintKeys bool      `json:"may_mint_keys" jsonschema_description:"Whether this key may make keys for other accounts."`
	MaySignIn   bool      `json:"may_sign_in" jsonschema_description:"Whether this key may make a login link for its own account."`
	ExpiresAt   time.Time `json:"expires_at,omitzero" jsonschema_description:"When the key stops working. Absent when it never does."`
}

func ( meKey ) APIName() ( name string ) { name = "MeKey"; return }

// getMe is the frontend's first call on every page load: it answers "who am
// I, what may I do, and what CSRF token do I echo back". Handing the token
// out here means no page needs a hidden form field or a template variable.
//
// "role" is the *effective* role, not the account's: a request made with a
// user-scoped API key belonging to an admin reports "user", because that is
// what it may actually do. account_role reports the account itself, for the
// rare caller that needs to tell the two apart. Reporting the account's role
// as "role" would have a client believe it has permissions the server will
// refuse to act on. The MCP whoami tool is this route, so the two cannot
// describe the same caller differently.
//
// @route("GET /api/me", summary="Who am I",
//     tag="Account",
//     description="The account this API key belongs to, the role it acts with (role -- never higher than "
//         "the key's own scope), and the account's own role.",
// )
func ( handlers *Handlers ) getMe( c fiber.Ctx , in *apidoc.None ) ( reply *meReply , err error ) {
	actor := security.ActorFrom( c )
	user := actor.User

	// is_owner tells the UI which account-management buttons to offer; the
	// server checks ownership again on every request that depends on it.
	owner_id , err := models.OwnerID( handlers.store( c ) )
	if err != nil { return }
	login_link , err := models.LiveLoginLink( handlers.store( c ) , user.ID )
	if err != nil { return }

	themes , themes_custom , err := handlers.myThemes( c , user )
	if err != nil { return }
	cfg := handlers.cfg()
	reply = &meReply{
		Authenticated:      true,
		ID:                 user.ID,
		DisplayName:        user.DisplayName,
		Role:               actor.Role,
		AccountRole:        user.Role,
		Contract:           portalContract,
		Capabilities:       handlers.capabilities(),
		IsOwner:            user.ID == owner_id,
		Owner:              user.ID == owner_id,
		Kind:               user.KindOrPerson(),
		LoginLink:          login_link,
		Maintenance:        cfg.MaintenanceMode(),
		Version:            handlers.Version,
		Skill:              handlers.Skill,
		SkillCommit:        handlers.SkillCommit,
		Announcement:       cfg.Announcement,
		Repo:               cfg.Repo,
		Description:        cfg.Description,
		ShowAbout:          cfg.ShowAbout,
		OpenapiURL:         handlers.openAPIURL(),
		APIDocURL:          handlers.apiDocURL(),
		Shortcuts:          myShortcuts( user ),
		Themes:             themes,
		ThemesCustom:       themes_custom,
		ThemeID:            user.ThemeID,
		TwoFactor:          user.TwoFactorOn(),
		TwoFactorEnabled:   cfg.TwoFactorEnabled,
		Auth:               actor.Method(),
		APIKeysEnabled:     cfg.APIKeysEnabled,
		// Whether track.js sends anything, and whether it sends clicks.
		LogsEnabled:        handlers.Logs.Enabled(),
		LogsUIClicks:       handlers.Logs.Enabled() && cfg.Logs.UIClicks,
		Scope:              security.ScopeFrom( c ),
	}
	// A view shows what the person sees, not how they sign in.
	if actor.Viewing() {
		reply.LoginLink = nil
		reply.Viewing = &meViewing{ LinkID: actor.Session.ViewLinkID }
		if link , link_err := models.GetViewLink( handlers.store( c ) , actor.Session.ViewLinkID ); link_err == nil && link.ShowBanner {
			reply.Viewing.ShowBanner = true
			reply.Viewing.Label = link.Label
		}
	}
	// The instance's name is the owner's label for it: only the owner sees
	// it (spec INST-31).
	if instance , ok := handlers.Guard.Instance( c ); ok {
		reply.Instance = &meInstance{ ID: instance.IID }
		if user.ID == owner_id { reply.Instance.Name = instance.Name }
	}
	// Only a session has a CSRF token. A key-authenticated request has no
	// ambient credential to protect, so there is nothing to hand back -- see
	// Guard.CheckCSRF.
	if actor.Session != nil {
		reply.CSRFToken = actor.Session.CSRFToken
	}
	if actor.APIKey != nil {
		reply.APIKeyID = actor.APIKey.ID
		reply.APIKeyName = actor.APIKey.Name
		reply.MayMintKeys = actor.APIKey.MayMintKeys
		reply.Key = meKey{ ID: actor.APIKey.ID , Name: actor.APIKey.Name , Role: actor.APIKey.Role , MayMintKeys: actor.APIKey.MayMintKeys , MaySignIn: actor.APIKey.MaySignIn }
		if actor.APIKey.ExpiresAt != nil { reply.Key.ExpiresAt = actor.APIKey.ExpiresAt.UTC() }
	}
	return
}

// portalContract is the version of ProjectPortal's contract this app
// speaks: what it may call from outside, field for field (the "Portal
// contract" section of the go-webserver skill's SKILL.md, which ProjectPortal's
// CROSS_PROJECT.md points at). The webserver-upgrade skill's status reads it.
const portalContract = 4

// capabilities are the optional parts of that contract this app has on right
// now. The portal turns each one on only when it is listed here.
func ( handlers *Handlers ) capabilities() ( result []string ) {
	// One line per capability, in the contract's order, so an app that left
	// one of them out drops its line and nothing else. E2EEDB has no
	// key_sign_in: no key makes its own login link here (see createMyLoginLink).
	result = []string{}
	keys := false
	keys = handlers.cfg().APIKeysEnabled
	result = append( result , "viewer_role" )
	result = append( result , "account_expiry" )
	if keys { result = append( result , "key_minting" ) }
if keys && handlers.cfg().PortalEnabled { result = append( result , "service_accounts" ) }
	if keys { result = append( result , "key_grants" ) }
	result = append( result , "error_codes" )
	if keys { result = append( result , "key_rotation" ) }
	result = append( result , "admin_sessions" )
	if handlers.cfg().PortalOn() { result = append( result , "owner_sign_in" ) }
	result = append( result , "user_theme" )
	result = append( result , "instances" )
	// Not instance_admin_sign_in: it is the portal's key reissuing an
	// instance admin's login link, and E2EEDB keeps reissue-login
	// session-only (see reissueLogin).
	result = append( result , "user_data_copy" )
	// Not view_links: the portal makes them with its key, and E2EEDB keeps
	// every way into an account away from keys (see createUserViewLink).
	result = append( result , "user_data_mirror" )
	result = append( result , "account_transfer" )
	result = append( result , "account_move" )
	return
}

// myShortcuts is never null, so the frontend can read it without checking.
func myShortcuts( user *models.User ) ( result map[string]string ) {
	result = user.Shortcuts
	if result == nil { result = map[string]string{} }
	return
}

type renameAccountRequest struct {
	DisplayName string `json:"display_name" jsonschema:"minLength=1,maxLength=80" error:"display name must be 1-80 characters"`
	// Expect is optional: the name the caller expects to replace. The
	// frontend always sends it, so its undo cannot overwrite a rename made
	// elsewhere.
	Expect *string `json:"expect,omitempty"`
}

// renameAccount changes the caller's own display name.
//
// @route("POST /api/account/rename", summary="Rename your account",
//     tag="Account", errors=(409,),
//     description="Change your own display name (1-80 characters). expect, when given, is the name you "
//         "think it has now; if someone changed it meanwhile the rename is refused with the current name, "
//         "so nothing is overwritten unseen.",
// )
func ( handlers *Handlers ) renameAccount( c fiber.Ctx , in *renameAccountRequest ) ( reply *renameUserReply , err error ) {
	if models.ValidDisplayName( in.DisplayName ) == false {
		err = refuse( fiber.StatusBadRequest , "display name must be 1-80 characters" )
		return
	}
	user := security.UserFrom( c )
	rename_err := models.RenameUser( handlers.store( c ) , user.ID , in.DisplayName , in.Expect )
	var conflict_err *models.RenameConflictError
	if errors.As( rename_err , &conflict_err ) {
		err = refuse( fiber.StatusConflict , conflict_err.Error() , fiber.Map{ "display_name": conflict_err.Current } )
		return
	}
	if rename_err != nil {
		err = rename_err
		return
	}
	handlers.audit( c , logs.KindAuth , "renamed own account" , fiber.Map{ "name": in.DisplayName } )
	reply = &renameUserReply{ Ok: true , DisplayName: in.DisplayName }
	return
}


// createMyLoginLink mints a login link for the caller's own account: the way
// to sign in on another device without asking an admin. Once by default, or
// reusable, like ReissueLogin -- it is ReissueLogin pointed at yourself, so it
// has the same effect: any link the account could still use stops working,
// and existing sessions stay signed in.
//
// Only a browser session may ask. An API key may not: the link becomes an
// ordinary browser session, which would open everything kept from keys (the
// API keys card, the owner's screens, minting keys, and here the keyring) to
// whoever holds one. E2EEDB leaves out the template's may_sign_in switch on
// purpose: no key here makes a login link (PLAN-security-fixes.md, H0).
//
// @route("POST /api/account/login-link", summary="A login link for yourself",
//     tag="Account", access=SESSION_ONLY,
//     description="A link that signs your own account in on a browser or another device. Only a browser "
//         "session may ask: an API key is refused, so that a key cannot turn itself into a session.",
// )
func ( handlers *Handlers ) createMyLoginLink( c fiber.Ctx , in *models.LoginLinkRequest ) ( reply *loginLinkReply , err error ) {
	actor := security.ActorFrom( c )
	options , refused := handlers.loginLinkOptions( c , *in )
	if refused != nil {
		err = refused
		return
	}
	credential , info , err := models.IssueLoginLink( handlers.store( c ) , actor.User.ID , options )
	if err != nil { return }
	handlers.audit( c , logs.KindAuth , "own login link created" , fiber.Map{ "max_uses": info.MaxUses , "expires_at": info.ExpiresAt } )
	made := newLoginLinkReply( credential , info )
	reply = &made
	return
}

// cancelMyLoginLink stops the caller's own live login link working.
//
// @route("POST /api/account/login-link/cancel", summary="Stop your own login link working",
//     tag="Account",
//     description="Void your account's live login link without making a new one. Devices it already signed "
//         "in stay signed in. Answers with removed: 0 or 1.",
// )
func ( handlers *Handlers ) cancelMyLoginLink( c fiber.Ctx , in *apidoc.None ) ( reply *cancelLoginLinkReply , err error ) {
	user_id := security.UserFrom( c ).ID
	removed , err := models.CancelLoginLink( handlers.store( c ) , user_id , user_id )
	if err != nil { return }
	handlers.audit( c , logs.KindAuth , "own login link cancelled" , fiber.Map{ "removed": removed } )
	reply = &cancelLoginLinkReply{ Ok: true , Removed: removed }
	return
}

// logout deletes the session server-side as well as clearing the cookie, so
// a copy of the cookie captured earlier is dead too.
//
// It is held to the CSRF token like every other state change. SameSite=Strict
// already stops another site from sending the cookie here, but not a page on
// a sibling subdomain, and being signed out by someone else's page is the
// first step of tricking a person into signing in to the wrong account.
//
// Called with an API key it does nothing and says so by succeeding: there is
// no session to destroy. A key is ended by revoking it, not by logging out.
//
// @route("POST /api/logout", summary="Sign out",
//     tag="Account",
//     mcp_http="Ends a browser session; a key has none to end.",
// )
func ( handlers *Handlers ) logout( c fiber.Ctx , in *apidoc.None ) ( reply *okReply , err error ) {
	handlers.audit( c , logs.KindAuth , "signed out" , nil )
	handlers.destroyCookieSession( c )
	handlers.Guard.ClearSessionCookie( c )
	reply = &okReply{ Ok: true }
	return
}

// openAPIURL is where the API reference is read: config/api.json in
// app.repo when that is set, so it opens as a page there, else this server's
// own copy, which needs the same sign-in.
func ( handlers *Handlers ) openAPIURL() ( result string ) {
	result = handlers.cfg().RepoFile( "config/api.json" )
	if result == "" {
		result = "/api/api.json"
	}
	return
}

