package client

import (
	bytes "bytes"
	context "context"
	rand "math/rand/v2"
	io "io"
	http "net/http"
	strconv "strconv"
	strings "strings"
	time "time"
)

// A request that got no good answer is sent again, a few times, waiting
// longer each time. What the server turned away before doing anything (429,
// 503) always is. A lost connection, 502 or 504 leaves open whether it was
// carried out, so after those only what is safe to do twice is sent again:
// reads, and writes the server can tell for the same one (IfVersion).

const defaultRetries = 3

// Variables so a test can run them faster.
var (
	firstWait = 250 * time.Millisecond
	// longestWait is the longest Retry-After waited out; a longer one is
	// answered to the caller at once.
	longestWait = 60 * time.Second
)

// WithRetries is how many more times a request is sent after a lost
// connection, a 429 or a 502-504 (default 3); 0 is never. The context given
// with each call ends the waiting.
func WithRetries( times int ) Option {
	return func( target *Client ) { target.retries = times }
}

// repeatable is whether a request may be sent again when it may already have
// been carried out.
func repeatable( method string , path string , body any ) ( ok bool ) {
	if method == http.MethodGet || path == "/api/docs/get" { return true }
	request , _ := body.( map[ string ]any )
	if path == "/api/docs/batch" {
		ops , _ := request[ "ops" ].( []Op )
		for _ , op := range ops {
			if op.IfVersion == nil { return false }
		}
		return true
	}
	// A move, or a change to a folder, answers a second send as a conflict.
	_ , ok = request[ "if_version" ]
	ok = ok && strings.Contains( path , "/docs/" ) && strings.HasSuffix( path , "/move" ) == false
	return
}

// send sends one request, again if it may, and reads the answer whole.
func ( client *Client ) send( ctx context.Context , method string , path string , body []byte , repeat bool ) ( response *http.Response , raw []byte , err error ) {
	for attempt := 0 ; ; attempt++ {
		response , raw , err = client.sendOnce( ctx , method , path , body )
		wait , again := retryIn( response , err , attempt , repeat )
		if again == false || attempt >= client.retries || ctx.Err() != nil { return }
		timer := time.NewTimer( wait )
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// retryIn is how long to wait before sending again, if at all.
func retryIn( response *http.Response , err error , attempt int , repeat bool ) ( wait time.Duration , again bool ) {
	wait = firstWait << min( attempt , 8 )
	wait += rand.N( wait )
	if err != nil { return wait , repeat }
	switch response.StatusCode {
	case http.StatusTooManyRequests , http.StatusServiceUnavailable:
		again = true
	case http.StatusBadGateway , http.StatusGatewayTimeout:
		again = repeat
	}
	if seconds , parse_err := strconv.Atoi( response.Header.Get( "Retry-After" ) ); parse_err == nil && seconds > 0 {
		wait = max( wait , time.Duration( seconds ) * time.Second )
		again = again && wait <= longestWait
	}
	return
}

func ( client *Client ) sendOnce( ctx context.Context , method string , path string , body []byte ) ( response *http.Response , raw []byte , err error ) {
	var reader io.Reader
	if body != nil { reader = bytes.NewReader( body ) }
	request , err := http.NewRequestWithContext( ctx , method , client.base + path , reader )
	if err != nil { return }
	request.Header.Set( "Authorization" , "Bearer " + client.apiKey )
	request.Header.Set( "Accept" , "application/json" )
	if body != nil { request.Header.Set( "Content-Type" , "application/json" ) }
	if response , err = client.http.Do( request ); err != nil { return }
	defer response.Body.Close()
	raw , err = io.ReadAll( io.LimitReader( response.Body , 64 << 20 ) )
	return
}
