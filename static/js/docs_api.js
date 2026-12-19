// The document routes as methods, for docs_client.js and docs_sync.js in any
// app: it sends, waits and sends again what is safe to send again, and turns
// refusals into Errors. It knows nothing of keys or plaintext.
//
// This app's own screens use api.js instead, which shows its own messages and
// signs people out.

class DocsApi {
  // base: the server, or a path on your own server that passes requests on to
  // it ("/e2eedb"); "" is this origin.
  // key: the API key (an access token's is parseToken( text ).api_key). Leave
  // it out when your own server adds it, or for a signed-in session.
  // headers: more headers, as an object or a function answering one.
  // body: more fields for every POST, the same way: a signed-in session's
  // ( () => ( { csrf_token } ) ).
  // retries: how many more times a request is sent (default 3).
  constructor( { base , key , headers , body , retries , timeout , fetch: send } = {} ) {
    this.base = ( base || "" ).replace( /\/+$/ , "" );
    this.key = key || null;
    this.headers = headers || null;
    this.extra = body || null;
    this.retries = retries === undefined ? 3 : retries;
    this.timeout = timeout || 60000;
    this.firstWait = 250;
    this.fetch = send || ( ( ...args ) => fetch( ...args ) );
  }

  async sending( more ) {
    const own = typeof this.headers === "function" ? await this.headers() : this.headers;
    return Object.assign( {} , more , own || {} , this.key ? { Authorization: "Bearer " + this.key } : {} );
  }

  // One request. repeat: it may be sent again even if it might already have
  // been carried out. What the server turned away before doing anything (429,
  // 503) always may.
  async request( method , path , body , repeat ) {
    for ( let attempt = 0; ; attempt++ ) {
      let error;
      try {
        return await this.once( method , path , body );
      } catch ( failed ) {
        error = failed;
      }
      const turned_away = error.status === 429 || error.status === 503;
      const unknown = error.status === 0 || error.status === 502 || error.status === 504;
      let wait = this.firstWait * 2 ** attempt * ( 1 + Math.random() );
      if ( error.retry_after ) wait = Math.max( wait , error.retry_after * 1000 );
      if ( !( turned_away || ( unknown && repeat ) ) || attempt >= this.retries || wait > 60000 ) throw error;
      await new Promise( ( resolve ) => setTimeout( resolve , wait ) );
    }
  }

  async once( method , path , body ) {
    const ended = new AbortController();
    const timer = setTimeout( () => ended.abort() , this.timeout );
    const options = { method: method , signal: ended.signal , headers: await this.sending( { Accept: "application/json" } ) , credentials: this.key ? "omit" : "same-origin" };
    if ( method !== "GET" ) {
      const extra = typeof this.extra === "function" ? await this.extra() : this.extra;
      options.headers[ "Content-Type" ] = "application/json";
      options.body = JSON.stringify( Object.assign( {} , body || {} , extra || {} ) );
    }
    let response , text;
    try {
      response = await this.fetch( this.base + path , options );
      text = await response.text();
    } catch ( lost ) {
      throw Object.assign( new Error( "offline" ) , { status: 0 , payload: {} , code: "offline" } );
    } finally {
      clearTimeout( timer );
    }
    let payload = null;
    try { payload = JSON.parse( text ); } catch ( error ) { /* a proxy's own page */ }
    if ( response.ok && payload ) return payload;
    const failed = new Error( ( payload && payload.error ) || response.statusText || "refused" );
    // A good status with something else in it came from in between (a captive
    // portal's sign-in page): as good as offline.
    failed.status = response.ok ? 0 : response.status;
    if ( response.ok ) failed.code = "offline";
    failed.payload = payload || {};
    failed.retry_after = Number( response.headers.get( "Retry-After" ) ) || 0;
    throw failed;
  }

  // Listens for changes: heard( { seq , feed } ) when there is something to
  // fetch, heard( { folders: true } ) when the folders changed. Answers when
  // the connection ends, and throws when the server says no. stop is an
  // AbortSignal.
  async stream( heard , stop ) {
    const ended = new AbortController();
    const end = () => ended.abort();
    if ( stop ) {
      if ( stop.aborted ) return;
      stop.addEventListener( "abort" , end );
    }
    // The server says something every 15 seconds; silence is a dead line.
    let quiet = setTimeout( end , 45000 );
    try {
      const response = await this.fetch( this.base + "/api/docs/stream" , { signal: ended.signal , headers: await this.sending( { Accept: "text/event-stream" } ) , credentials: this.key ? "omit" : "same-origin" , cache: "no-store" } );
      if ( !response.ok ) throw Object.assign( new Error( "refused" ) , { status: response.status , payload: {} } );
      const reader = response.body.getReader();
      const decoder = new TextDecoder();
      let held = "";
      for ( ;; ) {
        const { done , value } = await reader.read();
        if ( done ) return;
        clearTimeout( quiet );
        quiet = setTimeout( end , 45000 );
        held += decoder.decode( value , { stream: true } );
        const frames = held.split( "\n\n" );
        held = frames.pop();
        for ( const frame of frames ) {
          const field = ( name ) => ( frame.split( "\n" ).find( ( line ) => line.startsWith( name + ": " ) ) || "" ).slice( name.length + 2 );
          if ( field( "event" ) === "folders" ) heard( { folders: true } );
          if ( field( "event" ) === "docs" ) heard( JSON.parse( field( "data" ) ) );
        }
      }
    } catch ( error ) {
      if ( error.status ) throw error;
    } finally {
      clearTimeout( quiet );
      ended.abort();
      if ( stop ) stop.removeEventListener( "abort" , end );
    }
  }

  get( path ) { return this.request( "GET" , path , null , true ); }
  post( path , body , repeat ) { return this.request( "POST" , path , body , repeat ); }
  at( id , doc ) { return "/api/collections/" + encodeURIComponent( id ) + ( doc === undefined ? "" : "/docs/" + encodeURIComponent( doc ) ); }

  access() { return this.get( "/api/docs/access" ); }
  changes( since , limit , bodies ) { return this.get( "/api/changes?since=" + since + "&limit=" + limit + ( bodies ? "&include_body=true" : "" ) ); }
  batch( request ) { return this.post( "/api/docs/batch" , request , request.ops.every( ( op ) => op.if_version !== undefined ) ); }
  getDocs( refs ) { return this.post( "/api/docs/get" , { docs: refs } , true ); }

  doc( id , doc ) { return this.get( this.at( id , doc ) ); }
  docs( id , offset , limit , bodies ) { return this.get( this.at( id ) + "/docs?offset=" + offset + "&limit=" + limit + ( bodies ? "&include_body=true" : "" ) ); }
  setDoc( id , doc , body , version ) { return this.post( this.at( id , doc ) , version === undefined ? { body: body } : { body: body , if_version: version } , version !== undefined ); }
  deleteDoc( id , doc , version ) { return this.post( this.at( id , doc ) + "/delete" , version === undefined ? {} : { if_version: version } , version !== undefined ); }

  allCollections( offset , limit ) { return this.get( "/api/collections?offset=" + offset + "&limit=" + limit ); }
  createCollection( change ) { return this.post( "/api/collections" , change ); }
  updateCollection( id , change ) { return this.post( this.at( id ) , change ); }
  rotateCollection( id , locks ) { return this.post( this.at( id ) + "/rotate" , { locks: locks } ); }
  commitRotation( id ) { return this.post( this.at( id ) + "/rotate/commit" , {} ); }
}
