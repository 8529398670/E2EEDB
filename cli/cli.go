// Package cli is the binary's client commands: e2eedb get, set and rm read
// and write one document through the Go client, so a shell script gets the
// same end-to-end encryption a service does without writing Go.
//
// They read their server, API key and master key (or access token) from a
// small YAML file, by default ~/.config/e2eedb/client.yaml, which must not
// be readable by anyone but its owner.
package cli

import (
	context "context"
	json "encoding/json"
	errors "errors"
	flag "flag"
	fmt "fmt"
	io "io"
	os "os"
	filepath "path/filepath"
	strings "strings"
	time "time"

	client "github.com/8529398670/E2EEDB/client"
	config "github.com/8529398670/E2EEDB/server/config"
	yaml "gopkg.in/yaml.v3"
)

// Settings is the client config file.
type Settings struct {
	URL         string `yaml:"url"`
	APIKey      string `yaml:"api_key"`
	MasterKey   string `yaml:"master_key"`
	AccessToken string `yaml:"access_token"`
	// State remembers key rotations this client has seen (client.WithState).
	// Default: client-state.json beside the config file.
	State string `yaml:"state"`
}

// Commands are the subcommands this package answers.
var Commands = []string{ "get" , "set" , "rm" }

// UsageText lists them, for the binary's help.
func UsageText() string {
	return `Client commands (read ` + DefaultPath() + `, or -config FILE):
  e2eedb get COLLECTION/ID            print a document: text as it is, anything else as JSON
  e2eedb set COLLECTION/ID [TEXT]     store TEXT, or stdin when TEXT is left out
      -json                           the value is JSON, stored as it is, not as text
      -if-version N                   only if the document is at version N (0: only if new)
  e2eedb rm COLLECTION/ID             delete a document
      -if-version N                   only if the document is at version N

  The config file (mode 0600):
      url: https://docs.example.com
      api_key: <an API key from the Account screen>
      master_key: <the account's master key>
  or, for one shared collection, access_token: e2eedb-ck.... in place of
  api_key and master_key.
`
}

// DefaultPath is ~/.config/e2eedb/client.yaml.
func DefaultPath() string { return filepath.Join( config.DefaultAppDir() , "client.yaml" ) }

// Run runs one client command; command is one of Commands.
func Run( command string , arguments []string , stdin io.Reader , stdout io.Writer ) ( err error ) {
	flags := flag.NewFlagSet( "e2eedb " + command , flag.ContinueOnError )
	flags.SetOutput( io.Discard )
	configPath := flags.String( "config" , DefaultPath() , "" )
	asJSON := false
	ifVersion := int64( -1 )
	if command == "set" { flags.BoolVar( &asJSON , "json" , false , "" ) }
	if command == "set" || command == "rm" { flags.Int64Var( &ifVersion , "if-version" , -1 , "" ) }
	positional , err := parseInterleaved( flags , arguments )
	if err != nil { return }

	maxArgs := 1
	if command == "set" { maxArgs = 2 }
	if len( positional ) < 1 || len( positional ) > maxArgs {
		err = fmt.Errorf( "usage: see e2eedb help" )
		return
	}
	collection , id , err := splitAddress( positional[ 0 ] )
	if err != nil { return }

	store , err := open( *configPath )
	if err != nil { return }
	ctx , cancel := context.WithTimeout( context.Background() , 2 * time.Minute )
	defer cancel()

	var options []client.WriteOption
	if ifVersion >= 0 { options = append( options , client.IfVersion( ifVersion ) ) }

	switch command {
	case "get":
		var raw json.RawMessage
		if _ , err = store.Get( ctx , collection , id , &raw ); err != nil { return }
		err = printDoc( stdout , raw )
	case "set":
		var value []byte
		if len( positional ) == 2 {
			value = []byte( positional[ 1 ] )
		} else if value , err = io.ReadAll( stdin ); err != nil {
			return
		}
		var doc any = string( value )
		if asJSON {
			if json.Valid( value ) == false {
				err = errors.New( "-json: the value is not valid JSON" )
				return
			}
			doc = json.RawMessage( value )
		}
		_ , err = store.Set( ctx , collection , id , doc , options... )
	case "rm":
		_ , err = store.Delete( ctx , collection , id , options... )
	default:
		err = fmt.Errorf( "unknown command %q" , command )
	}
	return
}

// parseInterleaved lets flags come before or after the positional
// arguments, which the flag package alone does not.
func parseInterleaved( flags *flag.FlagSet , arguments []string ) ( positional []string , err error ) {
	for {
		if err = flags.Parse( arguments ); err != nil { return }
		arguments = flags.Args()
		if len( arguments ) == 0 { return }
		// "--" ends the flags: everything after it is positional.
		if arguments[ 0 ] == "--" {
			positional = append( positional , arguments[ 1: ]... )
			return
		}
		positional = append( positional , arguments[ 0 ] )
		arguments = arguments[ 1: ]
	}
}

// splitAddress splits COLLECTION/ID and checks both ids.
func splitAddress( address string ) ( collection string , id string , err error ) {
	collection , id , found := strings.Cut( address , "/" )
	if found == false || client.ValidCollectionID( collection ) == false || client.ValidDocID( id ) == false {
		err = fmt.Errorf( "%q is not COLLECTION/ID (each 1-64 or 1-128 of A-Z a-z 0-9 _ -)" , address )
	}
	return
}

// printDoc writes a text document exactly as stored, and anything else as
// indented JSON. A terminal gets a final newline if the text has none.
func printDoc( out io.Writer , raw json.RawMessage ) ( err error ) {
	var text string
	if json.Unmarshal( raw , &text ) != nil {
		var indented []byte
		if indented , err = json.MarshalIndent( raw , "" , "  " ); err != nil { return }
		text = string( indented ) + "\n"
	} else if isTerminal( out ) && strings.HasSuffix( text , "\n" ) == false {
		text += "\n"
	}
	_ , err = io.WriteString( out , text )
	return
}

func isTerminal( out io.Writer ) bool {
	file , ok := out.( *os.File )
	if ok == false { return false }
	info , err := file.Stat()
	return err == nil && info.Mode() & os.ModeCharDevice != 0
}

// open reads the config file and makes a client from it.
func open( path string ) ( store *client.Client , err error ) {
	settings , err := Load( path )
	if err != nil { return }
	options := []client.Option{ client.WithState( settings.State ) }
	if settings.AccessToken != "" {
		store , err = client.NewScoped( settings.URL , settings.AccessToken , options... )
	} else {
		store , err = client.New( settings.URL , settings.APIKey , settings.MasterKey , options... )
	}
	return
}

// Load reads and checks a client config file. It refuses one that anyone
// but its owner may read, since it holds the master key.
func Load( path string ) ( settings Settings , err error ) {
	info , err := os.Stat( path )
	if errors.Is( err , os.ErrNotExist ) {
		err = fmt.Errorf( "no client config at %s (see e2eedb help)" , path )
		return
	}
	if err != nil { return }
	if info.Mode().Perm() & 0o077 != 0 {
		err = fmt.Errorf( "%s holds keys, so it must be readable by its owner only: chmod 600 %s" , path , path )
		return
	}
	raw , err := os.ReadFile( path )
	if err != nil { return }
	decoder := yaml.NewDecoder( strings.NewReader( string( raw ) ) )
	decoder.KnownFields( true )
	if err = decoder.Decode( &settings ); err != nil && errors.Is( err , io.EOF ) == false {
		err = fmt.Errorf( "%s: %w" , path , err )
		return
	}
	err = nil
	switch {
	case settings.URL == "":
		err = fmt.Errorf( "%s: url is missing" , path )
	case settings.AccessToken != "" && ( settings.APIKey != "" || settings.MasterKey != "" ):
		err = fmt.Errorf( "%s: give access_token, or api_key and master_key, not both" , path )
	case settings.AccessToken == "" && ( settings.APIKey == "" || settings.MasterKey == "" ):
		err = fmt.Errorf( "%s: api_key and master_key are needed (or access_token)" , path )
	}
	if err != nil { return }
	if settings.State == "" {
		settings.State = filepath.Join( filepath.Dir( path ) , "client-state.json" )
	}
	return
}
