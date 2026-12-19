package static

import (
	exec "os/exec"
	testing "testing"
)

// The browser's crypto has to read and write exactly what the Go client does.
// The script runs docs_crypto.js on the vendored libsodium against
// client/testdata/vectors.json. Without Node there is nothing to run it with.
func TestBrowserCryptoMatchesTheVectors( t *testing.T ) {
	node , err := exec.LookPath( "node" )
	if err != nil { t.Skip( "node is not installed" ) }
	output , err := exec.Command( node , "../../scripts/check_crypto.js" ).CombinedOutput()
	if err != nil { t.Fatalf( "%s" , output ) }
}

// The Documents screen's key handling (docs_client.js under docs.js) against a dishonest server:
// what the Go client refuses, it refuses or asks about first.
func TestBrowserKeyHandling( t *testing.T ) {
	node , err := exec.LookPath( "node" )
	if err != nil { t.Skip( "node is not installed" ) }
	output , err := exec.Command( node , "../../scripts/check_docs_keys.js" ).CombinedOutput()
	if err != nil { t.Fatalf( "%s" , output ) }
}

// docs_client.js with nothing of this app's page around it, as another app
// uses it.
func TestBrowserClientWorksInAnotherApp( t *testing.T ) {
	node , err := exec.LookPath( "node" )
	if err != nil { t.Skip( "node is not installed" ) }
	output , err := exec.Command( node , "../../scripts/check_docs_client.js" ).CombinedOutput()
	if err != nil { t.Fatalf( "%s" , output ) }
}

// The folder tree (docs_tree.js) against a server that reports a loop of
// parents: it shows the folder as broken instead of hanging the tab.
func TestBrowserTreeSurvivesALoop( t *testing.T ) {
	node , err := exec.LookPath( "node" )
	if err != nil { t.Skip( "node is not installed" ) }
	output , err := exec.Command( node , "../../scripts/check_docs_tree.js" ).CombinedOutput()
	if err != nil { t.Fatalf( "%s" , output ) }
}
