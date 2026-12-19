// Documents that work offline: a copy on this device, every write kept here
// first and sent when it can be, and everyone else's changes brought in as
// they happen. README.md, "An app that works offline", shows how to use it;
// it needs docs_crypto.js, docs_client.js, vendor/sodium.js and something like
// docs_api.js.
//
// What it stores on the device is what the server stores: sealed bodies, ids,
// versions. Nothing can be read there without the keys.
//
// How it stays right:
//
//   - The device's database is the only truth. Tabs share it, every step is
//     one transaction, and one tab at a time (the lease) talks to the server.
//   - A write is sealed once and marked as sent before it goes. Until the
//     server has answered, that same body is sent again, which the server
//     knows for the same write. Newer writes to the document wait behind it.
//   - Every waiting write keeps the body it started from. When the server has
//     something else, the two sides and that start are merged, sealed and sent.
//   - When the server's change numbers start over (a restored backup, or
//     deletes this device never heard of were purged), everything is fetched
//     again and the waiting writes stay.

// The device's database. change( fn ) runs fn( tx ) as one transaction: all of
// it happens or none. Inside, fn may wait only for tx's own methods.
class SyncDatabase {
  constructor( name ) {
    this.name = name;
  }

  async open() {
    this.db = await new Promise( ( resolve , reject ) => {
      const request = indexedDB.open( this.name , 1 );
      request.onupgradeneeded = () => {
        request.result.createObjectStore( "docs" );
        request.result.createObjectStore( "files" );
        request.result.createObjectStore( "meta" );
        request.result.createObjectStore( "outbox" ).createIndex( "key" , "key" );
      };
      request.onsuccess = () => resolve( request.result );
      request.onerror = () => reject( request.error );
    } );
    // Deleting it from another tab must not wait for this one.
    this.db.onversionchange = () => this.db.close();
  }

  async change( fn ) {
    const transaction = this.db.transaction( [ "docs" , "files" , "meta" , "outbox" ] , "readwrite" );
    const done = new Promise( ( resolve , reject ) => {
      transaction.oncomplete = () => resolve();
      transaction.onerror = () => reject( transaction.error );
      transaction.onabort = () => reject( transaction.error || new Error( "aborted" ) );
    } );
    // Looked at only after fn, which may fail first.
    done.catch( () => {} );
    const ask = ( request ) => new Promise( ( resolve , reject ) => {
      request.onsuccess = () => resolve( request.result );
      request.onerror = () => reject( request.error );
    } );
    const tx = {
      get: ( store , key ) => ask( transaction.objectStore( store ).get( key ) ),
      put: ( store , key , value ) => ask( transaction.objectStore( store ).put( value , key ) ),
      delete: ( store , key ) => ask( transaction.objectStore( store ).delete( key ) ),
      clear: ( store ) => ask( transaction.objectStore( store ).clear() ),
      // Everything in store, in key order; only keys that start with prefix.
      all: ( store , prefix ) => ask( transaction.objectStore( store ).getAll( prefix ? IDBKeyRange.bound( prefix , prefix + "\uffff" ) : undefined ) ),
      // A document's waiting writes, oldest first.
      waiting: ( key ) => ask( transaction.objectStore( "outbox" ).index( "key" ).getAll( key ) ),
    };
    let answer;
    try {
      answer = await fn( tx );
    } catch ( error ) {
      try { transaction.abort(); } catch ( over ) { /* it ended by itself */ }
      throw error;
    }
    await done;
    return answer;
  }

  close() {
    if ( this.db ) this.db.close();
  }
}

// The same in memory, for a page that should leave nothing on the device, and
// for tests. What was not sent is gone with the page.
class SyncMemory {
  constructor() {
    this.stores = { docs: new Map() , files: new Map() , meta: new Map() , outbox: new Map() };
    this.queue = Promise.resolve();
  }

  async open() {}
  close() {}

  change( fn ) {
    const run = this.queue.then( async () => {
      const held = Object.fromEntries( Object.entries( this.stores ).map( ( [ name , rows ] ) => [ name , new Map( rows ) ] ) );
      const copy = ( value ) => ( value === undefined ? undefined : JSON.parse( JSON.stringify( value ) ) );
      const order = ( a , b ) => ( a[ 0 ] < b[ 0 ] ? -1 : 1 );
      const tx = {
        get: async ( store , key ) => copy( held[ store ].get( key ) ),
        put: async ( store , key , value ) => { held[ store ].set( key , copy( value ) ); },
        delete: async ( store , key ) => { held[ store ].delete( key ); },
        clear: async ( store ) => { held[ store ].clear(); },
        all: async ( store , prefix ) => Array.from( held[ store ] ).filter( ( [ key ] ) => !prefix || key.startsWith( prefix ) ).sort( order ).map( ( [ , value ] ) => copy( value ) ),
        waiting: async ( key ) => Array.from( held.outbox ).filter( ( [ , entry ] ) => entry.key === key ).sort( order ).map( ( [ , value ] ) => copy( value ) ),
      };
      const answer = await fn( tx );
      this.stores = held;
      return answer;
    } );
    this.queue = run.catch( () => {} );
    return run;
  }
}

class DocsSync {
  // client: a DocsClient with its keys set (scope or key). Its api also needs
  // changes( since , limit , bodies ), and stream( heard , stop ) to hear of
  // changes at once; DocsApi has both.
  // name: the device database's name, one for each account or access token on
  // this device. Keep it the same or what is waiting is not found again.
  // only( collection ): which collections to keep here; all when left out.
  // merge( edit ): settles an edit that met another one; see mergeFields, the
  // default. It may be async.
  // store: where to keep it all, instead of the browser's database.
  constructor( { client , name , only , merge , store } ) {
    if ( !name && !store ) throw new Error( "DocsSync needs a name for its database" );
    this.client = client;
    this.api = client.api;
    this.name = name;
    this.only = only || ( () => true );
    this.merge = merge || DocsSync.mergeFields;
    this.store = store || new SyncDatabase( "e2eedb-sync-" + name );
    this.me = DocsCrypto.newId();
    this.heard = new Map();
    // Opened bodies, so a list is not decrypted every time it is shown.
    this.texts = new Map();
    this.foldersDue = true;
    this.state = "stopped";
    this.live = false;
    this.lastSync = null;
    this.lastError = null;
    this.failures = 0;
    this.running = null;
    this.again = false;
    this.started = false;
    this.closed = false;
    this.told = "";
  }

  // ---- what an app uses -----------------------------------------------------

  // Opens the device's copy, which can be read and written from then on, and
  // starts syncing. It does not wait for the server.
  async start() {
    await this.store.open();
    const kept = await this.store.change( async ( tx ) => ( { folders: await tx.get( "meta" , "folders" ) , synced: await tx.get( "meta" , "synced" ) } ) );
    if ( kept.folders && !this.client.folders.page ) {
      this.client.folders.folders = new Map( kept.folders.entries.map( ( entry ) => [ entry.id , entry ] ) );
      this.client.folders.page = kept.folders.page;
    }
    this.lastSync = kept.synced || null;
    this.started = true;
    this.state = "idle";
    if ( this.name && typeof BroadcastChannel !== "undefined" ) {
      this.tabs = new BroadcastChannel( "e2eedb-sync-" + this.name );
      // Node keeps a process alive for one; a page has no unref.
      if ( this.tabs.unref ) this.tabs.unref();
      this.tabs.onmessage = ( event ) => {
        if ( event.data.changed.length ) this.tell( "change" , event.data.changed );
        // Saved there while this tab is the one syncing.
        if ( this.running ) this.again = true;
        this.tellStatus();
      };
    }
    if ( typeof window !== "undefined" && window.addEventListener ) {
      this.woken = () => { this.failures = 0; this.listen(); this.sync(); };
      this.shown = () => { if ( document.visibilityState === "visible" ) this.woken(); else this.unlisten(); };
      window.addEventListener( "online" , this.woken );
      document.addEventListener( "visibilitychange" , this.shown );
    }
    this.listen();
    this.sync();
  }

  // Stops syncing and lets go of the database. What is waiting stays in it.
  async close() {
    this.closed = true;
    this.started = false;
    clearTimeout( this.timer );
    this.unlisten();
    if ( this.woken ) {
      window.removeEventListener( "online" , this.woken );
      document.removeEventListener( "visibilitychange" , this.shown );
    }
    if ( this.tabs ) this.tabs.close();
    // A pass still waiting for the server finds the database gone, and ends.
    this.store.close();
    this.state = "stopped";
    this.tellStatus();
  }

  // Deletes everything on this device, what is waiting to be sent included,
  // and stops.
  async wipe() {
    this.closed = true;
    // The lease goes too, so a pass under way, in any tab, writes no more.
    await this.store.change( async ( tx ) => { for ( const name of [ "docs" , "files" , "meta" , "outbox" ] ) await tx.clear( name ); } );
    this.texts.clear();
    this.say( [] );
    await this.close();
  }

  // event: "change" with a list of { collection , id }, wherever the change
  // came from; "status" with status(); "conflict" with an edit (mergeFields).
  // Answers a function that stops it.
  on( event , fn ) {
    if ( !this.heard.has( event ) ) this.heard.set( event , new Set() );
    this.heard.get( event ).add( fn );
    return () => this.heard.get( event ).delete( fn );
  }

  // A document as this device has it, waiting writes included, or null:
  // { collection , id , value , pending , updated_at , body }. Give it to put
  // as from when saving an edit of it.
  async get( collection , id ) {
    const key = DocsSync.key( collection , id );
    const [ row , waiting ] = await this.store.change( async ( tx ) => [ await tx.get( "docs" , key ) , await tx.waiting( key ) ] );
    const top = DocsSync.top( row , waiting );
    return top ? this.record( collection , id , top ) : null;
  }

  // Every document in a collection, by id, like get. One that does not open
  // has error (wrong_key, corrupt) and no value.
  async list( collection ) {
    const [ rows , waiting ] = await this.store.change( async ( tx ) => [ await tx.all( "docs" , collection + "\n" ) , await tx.all( "outbox" ) ] );
    const found = new Map( rows.map( ( row ) => [ row.key , { row: row , waiting: [] } ] ) );
    for ( const entry of waiting ) {
      if ( entry.collection !== collection || entry.part ) continue;
      if ( !found.has( entry.key ) ) found.set( entry.key , { row: null , waiting: [] } );
      found.get( entry.key ).waiting.push( entry );
    }
    const records = [];
    for ( const key of Array.from( found.keys() ).sort() ) {
      const top = DocsSync.top( found.get( key ).row , found.get( key ).waiting );
      if ( !top ) continue;
      const id = key.slice( collection.length + 1 );
      try {
        records.push( await this.record( collection , id , top ) );
      } catch ( error ) {
        if ( !error.code ) throw error;
        records.push( { collection: collection , id: id , value: undefined , error: error.code , pending: top.pending , updated_at: top.updated_at , body: top.body } );
      }
    }
    return records;
  }

  // Saves value: here at once, on the server when it can be. Answers the
  // record as it now is.
  //
  // from is the record the edit started from (get's), or null when there was
  // none. If the document has changed since, the two edits are merged, so a
  // form left open does not undo what someone else did meanwhile. Left out,
  // value replaces whatever is there.
  async put( collection , id , value , { from } = {} ) {
    if ( value === undefined || value === null ) throw new Error( "put needs a value; use delete" );
    return this.write( collection , id , async ( now ) => {
      if ( from === undefined || ( from ? from.body : null ) === ( now ? now.body : null ) ) return value;
      const base = from ? await this.valueOf( collection , id , from.body ) : null;
      return this.settle( { collection: collection , id: id , base: base , mine: value , theirs: now ? now.value : null } );
    } );
  }

  // Runs change( value ) on the document as it is here (null when there is
  // none) and saves what it answers; undefined leaves it alone, null deletes.
  // change may run more than once.
  async update( collection , id , change ) {
    return this.write( collection , id , ( now ) => change( now ? now.value : null ) );
  }

  async delete( collection , id ) {
    await this.write( collection , id , () => null );
  }

  // Keeps a file (a Blob, File, ArrayBuffer or Uint8Array) here and uploads it
  // when it can. Answers its description, to save in the document it belongs
  // to. about: { name , type }.
  async putFile( collection , content , about ) {
    const kept = [];
    try {
      const file = await this.client.cutFile( collection , content , about , async ( id , body ) => {
        kept.push( id );
        await this.store.change( ( tx ) => tx.put( "files" , id , { id: id , body: body , uploaded: false } ) );
      } );
      await this.store.change( async ( tx ) => {
        for ( const id of kept ) await this.enqueue( tx , { collection: collection , id: id , part: true , op: "set" , version: 0 } );
      } );
      this.saved( [] );
      return file;
    } catch ( error ) {
      await this.store.change( async ( tx ) => { for ( const id of kept ) await tx.delete( "files" , id ); } );
      throw error;
    }
  }

  // A file's bytes, from this device if it has them, else from the server,
  // and then kept here (dropFiles).
  async getFile( file ) {
    return this.client.joinFile( file , async ( ids ) => {
      const held = await this.store.change( ( tx ) => Promise.all( ids.map( ( id ) => tx.get( "files" , id ) ) ) );
      const bodies = held.map( ( row ) => ( row ? row.body : null ) );
      const missing = ids.filter( ( id , at ) => !bodies[ at ] );
      if ( missing.length ) {
        const fetched = await this.client.fetchBodies( missing.map( ( id ) => ( { collection: file.collection , id: id } ) ) );
        await this.store.change( async ( tx ) => {
          for ( const [ at , id ] of missing.entries() ) if ( fetched[ at ] ) await tx.put( "files" , id , { id: id , body: fetched[ at ] , uploaded: true } );
        } );
        missing.forEach( ( id , at ) => { bodies[ ids.indexOf( id ) ] = fetched[ at ]; } );
      }
      return bodies;
    } );
  }

  // Deletes a file, here and on the server. Deleting the document that
  // describes it does not.
  async deleteFile( file ) {
    const ids = this.client.partIds( file );
    await this.store.change( async ( tx ) => {
      for ( const id of ids ) {
        await tx.delete( "files" , id );
        const waiting = await tx.waiting( DocsSync.key( file.collection , id ) );
        if ( waiting.some( ( entry ) => entry.op === "delete" ) ) continue;
        for ( const entry of waiting ) if ( !entry.sent ) await tx.delete( "outbox" , entry.n );
        if ( !waiting.length || waiting.some( ( entry ) => entry.sent ) ) await this.enqueue( tx , { collection: file.collection , id: id , part: true , op: "delete" } );
      }
    } );
    this.saved( [] );
  }

  // Frees the space of files kept here that the server has.
  async dropFiles() {
    await this.store.change( async ( tx ) => {
      for ( const row of await tx.all( "files" ) ) if ( row.uploaded ) await tx.delete( "files" , row.id );
    } );
  }

  // What is waiting to be sent, oldest first: { n , collection , id , op ,
  // error }. error is why the server refused it last time, or null.
  async pending() {
    const waiting = await this.store.change( ( tx ) => tx.all( "outbox" ) );
    return waiting.map( ( entry ) => ( { n: entry.n , collection: entry.collection , id: entry.id , op: entry.op , error: entry.error || null } ) );
  }

  // Gives up everything waiting for one document; it is then as the server
  // has it.
  async discard( collection , id ) {
    const key = DocsSync.key( collection , id );
    await this.store.change( async ( tx ) => { for ( const entry of await tx.waiting( key ) ) await tx.delete( "outbox" , entry.n ); } );
    this.saved( [ { collection: collection , id: id } ] );
  }

  // { state , pending , refused , live , last_sync , error }. state is
  // "syncing", "idle" (all done), "offline" or "error" (it keeps trying; error
  // says why), "signed_out" (the key or the session is no good: call sync()
  // once it is) or "stopped".
  // refused is how many waiting writes the server said no to (pending()).
  async status() {
    const waiting = this.started ? await this.store.change( ( tx ) => tx.all( "outbox" ) ) : [];
    return { state: this.state , pending: waiting.length , refused: waiting.filter( ( entry ) => entry.error ).length , live: this.live , last_sync: this.lastSync , error: this.lastError };
  }

  // Syncs now. Answers once that is done, or could not be; see status().
  sync() {
    if ( !this.started ) return Promise.resolve();
    clearTimeout( this.timer );
    if ( this.running ) {
      this.again = true;
      return this.running;
    }
    this.running = ( async () => {
      do {
        this.again = false;
        await this.pass();
      } while ( this.again && !this.closed );
    } )().finally( () => {
      this.running = null;
      if ( this.closed ) return;
      // Nudges come at once when live; this is for when they do not.
      const wait = this.state === "offline" || this.state === "error" ? Math.min( 60000 , 1000 * 2 ** this.failures ) * ( 0.5 + Math.random() ) : this.state === "elsewhere" ? 3000 : this.live ? 300000 : 30000;
      if ( this.state !== "signed_out" ) {
        this.timer = setTimeout( () => this.sync() , wait );
        if ( this.timer.unref ) this.timer.unref();
      }
      if ( this.state === "elsewhere" ) this.state = "idle";
      this.tellStatus();
    } );
    return this.running;
  }

  // The default merge, of fields. edit is { collection , id , base , mine ,
  // theirs , clashes }: the document as the edit found it, as edited here, and
  // as it is on the server; null for none. It answers the merged value, null
  // for no document.
  //
  // Objects are merged field by field, inner ones too; anything else is one
  // field. Where both sides changed the same one, this device's stays and the
  // field's path goes in clashes. A document deleted on one side and edited on
  // the other: deleted there, it stays deleted, and edited there, the edit
  // stays; clashes gets "". Every merge with clashes is told as "conflict".
  static mergeFields( edit ) {
    const plain = ( value ) => value !== null && typeof value === "object" && !Array.isArray( value );
    const merge = ( base , mine , theirs , path ) => {
      if ( DocsSync.same( mine , theirs ) || DocsSync.same( base , theirs ) ) return mine;
      if ( DocsSync.same( base , mine ) ) return theirs;
      if ( plain( mine ) && plain( theirs ) ) {
        const from = plain( base ) ? base : {};
        const merged = {};
        for ( const name of new Set( [ ...Object.keys( theirs ) , ...Object.keys( mine ) ] ) ) {
          const own = ( value ) => ( Object.prototype.hasOwnProperty.call( value , name ) ? value[ name ] : undefined );
          const value = merge( own( from ) , own( mine ) , own( theirs ) , path ? path + "." + name : name );
          if ( value !== undefined ) Object.defineProperty( merged , name , { value: value , enumerable: true , writable: true , configurable: true } );
        }
        return merged;
      }
      edit.clashes.push( path );
      return mine;
    };
    if ( edit.mine === null || edit.theirs === null ) {
      if ( DocsSync.same( edit.base , edit.mine ) ) return edit.theirs;
      if ( DocsSync.same( edit.base , edit.theirs ) ) return edit.mine;
      if ( edit.mine !== edit.theirs ) edit.clashes.push( "" );
      return edit.theirs;
    }
    return merge( edit.base , edit.mine , edit.theirs , "" );
  }

  // ---- the device's copy ----------------------------------------------------

  static key( collection , id ) { return collection + "\n" + id; }

  // Whether two JSON values say the same, whatever the order of their names.
  static same( a , b ) {
    if ( a === b ) return true;
    if ( a === null || b === null || typeof a !== "object" || typeof b !== "object" || Array.isArray( a ) !== Array.isArray( b ) ) return false;
    const names = Object.keys( a );
    return names.length === Object.keys( b ).length && names.every( ( name ) => Object.prototype.hasOwnProperty.call( b , name ) && DocsSync.same( a[ name ] , b[ name ] ) );
  }

  // What a document is here: its newest waiting write, else the server's.
  static top( row , waiting ) {
    const last = waiting[ waiting.length - 1 ];
    if ( last ) return last.op === "delete" ? null : { body: last.body , updated_at: last.at , pending: true };
    return row ? { body: row.body , updated_at: row.updated_at , pending: false } : null;
  }

  async record( collection , id , top ) {
    return { collection: collection , id: id , value: await this.valueOf( collection , id , top.body ) , pending: top.pending , updated_at: top.updated_at , body: top.body };
  }

  async valueOf( collection , id , body ) {
    let text = this.texts.get( body );
    if ( text === undefined ) {
      text = await this.client.openBody( collection , id , body );
      this.remember( body , text );
    }
    return JSON.parse( text );
  }

  remember( body , text ) {
    if ( this.texts.size >= 20000 ) this.texts.delete( this.texts.keys().next().value );
    this.texts.set( body , text );
  }

  async sealed( collection , id , value ) {
    const text = JSON.stringify( value );
    const body = await this.client.sealBody( collection , id , text );
    this.remember( body , text );
    return body;
  }

  // Works out a new value from the document as it is, seals it and queues it,
  // again if the document changed in between.
  async write( collection , id , work ) {
    DocsCrypto.checkIds( collection , id );
    const key = DocsSync.key( collection , id );
    for ( ;; ) {
      const now = await this.get( collection , id );
      const value = await work( now );
      if ( value === undefined || ( value === null && !now ) ) return now;
      const body = value === null ? null : await this.sealed( collection , id , value );
      const done = await this.store.change( async ( tx ) => {
        const row = await tx.get( "docs" , key );
        const waiting = await tx.waiting( key );
        const top = DocsSync.top( row , waiting );
        if ( ( top ? top.body : null ) !== ( now ? now.body : null ) ) return false;
        const last = waiting[ waiting.length - 1 ];
        const op = body === null ? "delete" : "set";
        const at = new Date().toISOString();
        if ( last && !last.sent ) {
          // Never sent, so it can simply become the newer one. Made and
          // deleted before anyone heard of it, it never was.
          if ( op === "delete" && waiting.length === 1 && last.version === 0 ) await tx.delete( "outbox" , last.n );
          else await tx.put( "outbox" , last.n , { ...last , op: op , body: body , at: at , error: null } );
          return true;
        }
        const version = last ? null : row ? row.version : 0;
        await this.enqueue( tx , { collection: collection , id: id , op: op , body: body , version: version , base: top ? top.body : null , at: at } );
        return true;
      } );
      if ( !done ) continue;
      this.saved( [ { collection: collection , id: id } ] );
      return this.get( collection , id );
    }
  }

  // Adds a waiting write: { n , key , collection , id , op , body , version ,
  // base , sent , error , at , part }. version is the one it was made over (0
  // none, null: whatever the write before it becomes); base the body it
  // started from. A part of a file has no body here: "files" holds it.
  async enqueue( tx , entry ) {
    const n = ( ( await tx.get( "meta" , "n" ) ) || 0 ) + 1;
    await tx.put( "meta" , "n" , n );
    await tx.put( "outbox" , n , { n: n , key: DocsSync.key( entry.collection , entry.id ) , sent: false , error: null , ...entry } );
  }

  // Something was saved here: tell everyone, and send it.
  saved( changed ) {
    this.say( changed );
    this.sync();
  }

  say( changed ) {
    if ( changed.length ) this.tell( "change" , changed );
    if ( this.tabs ) this.tabs.postMessage( { changed: changed } );
    this.tellStatus();
  }

  tell( event , what ) {
    for ( const fn of this.heard.get( event ) || [] ) {
      try { fn( what ); } catch ( error ) { console.error( error ); }
    }
  }

  async tellStatus() {
    if ( !this.heard.has( "status" ) ) return;
    try {
      const status = await this.status();
      const text = JSON.stringify( status );
      if ( text === this.told ) return;
      this.told = text;
      this.tell( "status" , status );
    } catch ( error ) { /* closed meanwhile */ }
  }

  // ---- hearing of changes ---------------------------------------------------

  // Keeps a stream open while the page is in view: a browser allows only a few
  // connections to one server, and hidden tabs must not use them up.
  listen() {
    if ( !this.api.stream || this.ears || this.closed || ( typeof document !== "undefined" && document.visibilityState === "hidden" ) ) return;
    const ears = this.ears = new AbortController();
    ( async () => {
      for ( let failures = 0; !ears.signal.aborted; failures++ ) {
        try {
          await this.api.stream( ( event ) => {
            failures = 0;
            this.live = true;
            this.hear( event );
          } , ears.signal );
        } catch ( error ) {
          if ( error.status === 401 || error.status === 403 || error.status === 404 ) break;
        }
        this.live = false;
        // What changed while it was away is asked for, folders included.
        this.foldersDue = true;
        this.tellStatus();
        if ( ears.signal.aborted ) return;
        await new Promise( ( resolve ) => {
          const timer = setTimeout( resolve , Math.min( 60000 , 1000 * 2 ** failures ) * ( 0.5 + Math.random() ) );
          if ( timer.unref ) timer.unref();
          ears.signal.addEventListener( "abort" , () => { clearTimeout( timer ); resolve(); } );
        } );
      }
      if ( this.ears === ears ) this.ears = null;
    } )();
  }

  unlisten() {
    if ( this.ears ) this.ears.abort();
    this.ears = null;
    this.live = false;
  }

  async hear( event ) {
    if ( event.folders ) {
      this.foldersDue = true;
      this.sync();
      return;
    }
    try {
      const at = await this.store.change( ( tx ) => tx.get( "meta" , "at" ) );
      if ( !at || at.full || at.feed !== event.feed || at.since !== event.seq ) this.sync();
      else this.tellStatus();
    } catch ( error ) { /* closed meanwhile */ }
  }

  // ---- one pass -------------------------------------------------------------

  // How long a tab holds the right to sync, and how often it renews it.
  // Another takes over when one was closed in the middle.
  async lease() {
    return this.store.change( async ( tx ) => {
      const held = await tx.get( "meta" , "lease" );
      if ( held && held.owner !== this.me && held.until > Date.now() ) return false;
      await tx.put( "meta" , "lease" , { owner: this.me , until: Date.now() + 20000 } );
      return true;
    } );
  }

  // A transaction of the pass: refused once another tab took over.
  async step( fn ) {
    return this.store.change( async ( tx ) => {
      const held = await tx.get( "meta" , "lease" );
      if ( !held || held.owner !== this.me ) throw Object.assign( new Error( "another tab took over" ) , { code: "lease" } );
      return fn( tx );
    } );
  }

  async pass() {
    let changed = [];
    this.note = ( collection , id ) => changed.push( { collection: collection , id: id } );
    let renew = null;
    try {
      if ( !( await this.lease() ) ) {
        this.state = "elsewhere";
        return;
      }
      renew = setInterval( () => {
        this.step( ( tx ) => tx.put( "meta" , "lease" , { owner: this.me , until: Date.now() + 20000 } ) ).catch( () => {} );
      } , 5000 );
      this.state = "syncing";
      this.tellStatus();
      if ( this.foldersDue ) await this.refreshFolders();
      await this.pull();
      if ( changed.length ) { this.say( changed ); changed = []; }
      if ( await this.push() ) await this.pull();
      if ( this.foldersDue ) await this.refreshFolders();
      this.state = "idle";
      this.lastError = null;
      this.failures = 0;
      this.lastSync = new Date().toISOString();
      await this.step( ( tx ) => tx.put( "meta" , "synced" , this.lastSync ) );
    } catch ( error ) {
      if ( this.closed ) return;
      if ( error.code === "lease" ) {
        this.state = "elsewhere";
        return;
      }
      this.failures++;
      this.lastError = error.code || ( error.payload && error.payload.error ) || error.message || "error";
      this.state = error.status === 401 ? "signed_out" : [ 0 , 429 , 502 , 503 , 504 ].includes( error.status ) ? "offline" : "error";
      if ( error.status === undefined && !error.code ) console.error( error );
    } finally {
      clearInterval( renew );
      if ( this.state !== "elsewhere" ) {
        try {
          await this.store.change( async ( tx ) => {
            const held = await tx.get( "meta" , "lease" );
            if ( held && held.owner === this.me ) await tx.delete( "meta" , "lease" );
          } );
        } catch ( error ) { /* it runs out by itself */ }
      }
      if ( changed.length ) this.say( changed );
    }
  }

  // Reads the folders again, keeps them for opening documents offline, and
  // brings in what a folder moved into view holds: the feed never repeats it.
  async refreshFolders() {
    this.foldersDue = false;
    try {
      const locks = ( entries ) => JSON.stringify( entries.map( ( entry ) => [ entry.id , entry.lock , entry.next_lock ] ).sort() );
      const before = await this.step( ( tx ) => tx.get( "meta" , "folders" ) );
      await this.client.folders.refresh();
      const entries = Array.from( this.client.folders.folders.values() );
      if ( before && locks( before.entries ) !== locks( entries ) ) {
        // Waiting writes may be sealed with keys that are about to go: read
        // them while these are here, to seal them again (sealAgain).
        for ( const entry of await this.step( ( tx ) => tx.all( "outbox" ) ) ) {
          if ( entry.part ) continue;
          for ( const body of [ entry.body , entry.base ] ) {
            if ( body ) try { await this.valueOf( entry.collection , entry.id , body ); } catch ( error ) { /* told when it is sent */ }
          }
        }
        this.client.forgetKeys();
      }
      const had = new Set( before ? before.entries.map( ( entry ) => entry.id ) : [] );
      const has = new Set( entries.map( ( entry ) => entry.id ) );
      for ( const entry of entries ) {
        if ( !before || had.has( entry.id ) || !entry.count || !this.only( entry.id ) ) continue;
        for ( let offset = 0; offset !== null && offset !== undefined; ) {
          const page = await this.api.docs( entry.id , offset , 200 , true );
          await this.step( async ( tx ) => {
            const at = await tx.get( "meta" , "at" );
            for ( const row of page.docs ) if ( row.collection === entry.id ) await this.take( tx , row , at ? at.round : 1 );
          } );
          offset = page.next;
        }
      }
      await this.step( async ( tx ) => {
        for ( const id of had ) {
          if ( has.has( id ) ) continue;
          for ( const row of await tx.all( "docs" , id + "\n" ) ) {
            await tx.delete( "docs" , row.key );
            this.note( row.collection , row.id );
          }
        }
        await tx.put( "meta" , "folders" , { entries: entries , page: { ...this.client.folders.page , collections: [] } } );
      } );
    } catch ( error ) {
      this.foldersDue = true;
      throw error;
    }
  }

  // ---- bringing changes in ----

  async pull() {
    for ( let starts = 0; ; ) {
      const at = ( await this.step( ( tx ) => tx.get( "meta" , "at" ) ) ) || { feed: "" , since: 0 , round: 1 , full: true };
      let page;
      try {
        page = await this.api.changes( at.since , 500 , true );
      } catch ( error ) {
        if ( error.status !== 410 || starts++ > 2 ) throw error;
        await this.startOver( "" );
        continue;
      }
      if ( at.feed && page.feed !== at.feed ) {
        if ( starts++ > 2 ) throw DocsCrypto.fail( "corrupt" );
        await this.startOver( page.feed );
        continue;
      }
      if ( page.more && !( page.next_since > at.since ) ) throw DocsCrypto.fail( "corrupt" );
      await this.step( async ( tx ) => {
        for ( const row of page.changes ) await this.take( tx , row , at.round );
        const next = { feed: page.feed , since: page.next_since , round: at.round , full: at.full && page.more };
        // Everything the server has was seen: what was not is gone.
        if ( at.full && !page.more ) {
          for ( const row of await tx.all( "docs" ) ) {
            if ( row.round === at.round ) continue;
            await tx.delete( "docs" , row.key );
            this.note( row.collection , row.id );
          }
        }
        await tx.put( "meta" , "at" , next );
      } );
      if ( page.changes.some( ( row ) => !row.deleted && !this.client.folders.get( row.collection ) ) ) this.foldersDue = true;
      if ( !page.more ) return;
    }
  }

  // The change numbers are not the ones this device knew: everything is
  // fetched again, and versions seen before mean nothing now. A write that was
  // on its way may be gone with them, so it is looked at afresh.
  async startOver( feed ) {
    await this.step( async ( tx ) => {
      const at = await tx.get( "meta" , "at" );
      await tx.put( "meta" , "at" , { feed: feed , since: 0 , round: ( at ? at.round : 0 ) + 1 , full: true } );
      for ( const entry of await tx.all( "outbox" ) ) if ( entry.sent ) await tx.put( "outbox" , entry.n , { ...entry , sent: false } );
    } );
  }

  // One row of the feed (or of a listing, or a fetch) into the device's copy.
  async take( tx , row , round ) {
    if ( row.id.startsWith( DocsClient.FILE_PART ) ) {
      if ( row.deleted ) await tx.delete( "files" , row.id );
      return;
    }
    if ( !this.only( row.collection ) ) return;
    const key = DocsSync.key( row.collection , row.id );
    const had = await tx.get( "docs" , key );
    if ( had && had.round === round && had.seq > row.seq ) return;
    const waiting = await tx.waiting( key );
    if ( row.deleted ) {
      if ( had ) await tx.delete( "docs" , key );
    } else {
      if ( !row.body ) return;
      await tx.put( "docs" , key , { key: key , collection: row.collection , id: row.id , version: row.version , seq: row.seq , updated_at: row.updated_at , body: row.body , round: round } );
    }
    // Our own write coming back, whose answer was lost.
    const first = waiting[ 0 ];
    if ( first && first.op === "set" && !row.deleted && first.body === row.body ) await this.landed( tx , first , row.version );
    else if ( !waiting.length && ( row.deleted ? had : !had || had.body !== row.body ) ) this.note( row.collection , row.id );
  }

  // A waiting write is done. The one behind it was made over it, so it goes
  // over the version it became. Its base stays the body it started from: if
  // that is not what landed (it was merged on the way), it is merged in turn.
  async landed( tx , entry , version ) {
    await tx.delete( "outbox" , entry.n );
    const next = ( await tx.waiting( entry.key ) ).find( ( other ) => other.n !== entry.n );
    if ( next && next.version === null ) await tx.put( "outbox" , next.n , { ...next , version: version } );
  }

  // ---- sending ----

  // Sends what is waiting until nothing is, or only what was refused. Answers
  // whether anything was sent.
  async push() {
    let any = false;
    const refused = new Set();
    for ( let round = 0; round < 1000 && !this.closed; round++ ) {
      const heads = await this.heads( refused );
      if ( !heads.length ) return any;
      if ( await this.reconcile( heads , refused ) ) continue;
      await this.send( heads , refused );
      any = true;
    }
    return any;
  }

  // The first waiting write of each document, oldest first, with the
  // document as the server last had it.
  async heads( refused ) {
    return this.step( async ( tx ) => {
      const seen = new Set();
      const heads = [];
      for ( const entry of await tx.all( "outbox" ) ) {
        if ( seen.has( entry.key ) ) continue;
        seen.add( entry.key );
        if ( !refused.has( entry.key ) ) heads.push( { entry: entry , row: entry.part ? null : await tx.get( "docs" , entry.key ) } );
      }
      return heads;
    } );
  }

  // Merges the writes not yet sent that were made over something else than
  // what the server has. Answers whether any was, so the list is read again.
  async reconcile( heads , refused ) {
    let any = false;
    for ( const { entry , row } of heads ) {
      if ( entry.part || entry.sent ) continue;
      const version = row ? row.version : 0 , body = row ? row.body : null;
      if ( entry.version === version && entry.base === body ) continue;
      any = true;
      const value = ( at ) => ( at === null ? null : this.valueOf( entry.collection , entry.id , at ) );
      let merged , theirs , clean;
      try {
        theirs = await value( body );
        const mine = entry.op === "delete" ? null : await value( entry.body );
        let base = null;
        // A start that no longer opens (its keys were rotated) is no start:
        // every difference then counts as both sides'.
        try { base = await value( entry.base ); } catch ( error ) { if ( !error.code ) throw error; }
        merged = await this.settle( { collection: entry.collection , id: entry.id , base: base , mine: mine , theirs: theirs } );
        clean = DocsSync.same( merged , theirs );
        merged = clean || merged === null ? null : await this.sealed( entry.collection , entry.id , merged );
      } catch ( error ) {
        if ( error.status !== undefined || !error.code ) throw error;
        await this.refuse( entry , error.code , refused );
        continue;
      }
      await this.step( async ( tx ) => {
        const now = await tx.get( "outbox" , entry.n );
        // Edited again, or discarded, meanwhile: the next round looks.
        if ( !now || now.sent || now.body !== entry.body || now.op !== entry.op ) return;
        if ( clean ) await this.landed( tx , now , version );
        else await tx.put( "outbox" , entry.n , { ...now , op: merged === null ? "delete" : "set" , body: merged , version: version , base: body } );
        this.note( entry.collection , entry.id );
      } );
    }
    return any;
  }

  // Runs the app's merge, and tells of a conflict it could not settle without
  // losing something.
  async settle( edit ) {
    edit.clashes = [];
    const result = await this.merge( edit );
    // null is "no document"; nothing at all is a merge that forgot to answer,
    // which must not delete anything.
    if ( result === undefined ) throw new Error( "merge answered nothing" );
    edit.result = result;
    if ( edit.clashes.length ) this.tell( "conflict" , edit );
    return edit.result;
  }

  async refuse( entry , why , refused ) {
    refused.add( entry.key );
    await this.step( async ( tx ) => {
      const now = await tx.get( "outbox" , entry.n );
      if ( now ) await tx.put( "outbox" , entry.n , { ...now , sent: false , error: why } );
    } );
  }

  // One request's worth of heads.
  async send( heads , refused ) {
    const page = this.client.folders.page || {};
    const most = page.max_batch || 100;
    const room = ( page.max_body_bytes || 1048576 ) * 0.95 - 500;
    const picked = await this.step( async ( tx ) => {
      const at = await tx.get( "meta" , "at" );
      const ops = [];
      let used = 0;
      for ( const { entry } of heads ) {
        const now = await tx.get( "outbox" , entry.n );
        if ( !now || now.body !== entry.body || now.op !== entry.op ) continue;
        const op = { op: now.op , collection: now.collection , id: now.id };
        if ( now.version ) op.if_version = now.version;
        else if ( now.op === "set" ) op.if_version = 0;
        if ( now.op === "set" ) {
          op.body = now.part ? ( ( await tx.get( "files" , now.id ) ) || {} ).body : now.body;
          if ( !op.body ) { await tx.delete( "outbox" , now.n ); continue; }
        }
        const size = ( op.body || "" ).length + now.collection.length + now.id.length + 120;
        if ( ops.length && ( ops.length >= most || used + size > room ) ) break;
        used += size;
        ops.push( { entry: now , op: op } );
        await tx.put( "outbox" , now.n , { ...now , sent: true } );
      }
      return { feed: at.feed , ops: ops };
    } );
    if ( !picked.ops.length ) return;
    const alone = picked.ops.length === 1;
    let reply;
    try {
      reply = await this.api.batch( { if_feed: picked.feed , ops: picked.ops.map( ( each ) => each.op ) } );
    } catch ( error ) {
      const why = error.payload && error.payload.error;
      if ( why === "feed_changed" ) return this.pull();
      // Refused whole for what is in it: each by itself finds which one.
      if ( error.status === 413 || error.status === 400 ) {
        if ( alone ) return this.refuse( picked.ops[ 0 ].entry , why || "refused" , refused );
        for ( const each of picked.ops ) await this.send( [ each ] , refused );
        return;
      }
      throw error;
    }
    if ( !reply.results || reply.results.length !== picked.ops.length ) throw DocsCrypto.fail( "corrupt" );
    const stale = [] , conflicts = [];
    for ( const [ at , { entry , op } ] of picked.ops.entries() ) {
      const result = reply.results[ at ];
      const gone = op.op === "delete" && result.status === 404 && result.error === "no such document";
      if ( result.status === 200 || gone ) await this.step( ( tx ) => this.answered( tx , entry , op , result.doc ) );
      else if ( result.error === "version_conflict" && !entry.part ) conflicts.push( entry );
      else if ( result.error === "stale_key" ) stale.push( entry );
      else await this.refuse( entry , result.error || "refused" , refused );
    }
    if ( conflicts.length ) await this.fetchConflicts( conflicts );
    if ( stale.length ) await this.sealAgain( stale , refused );
  }

  async answered( tx , entry , op , doc ) {
    const now = await tx.get( "outbox" , entry.n );
    if ( entry.part ) {
      const held = op.op === "set" ? await tx.get( "files" , entry.id ) : null;
      if ( held ) await tx.put( "files" , entry.id , { ...held , uploaded: true } );
    } else if ( op.op === "delete" ) {
      await tx.delete( "docs" , entry.key );
    } else if ( this.only( entry.collection ) ) {
      const at = await tx.get( "meta" , "at" );
      await tx.put( "docs" , entry.key , { key: entry.key , collection: entry.collection , id: entry.id , version: doc.version , seq: doc.seq , updated_at: doc.updated_at , body: op.body , round: at.round } );
    }
    if ( now ) await this.landed( tx , now , op.op === "delete" ? 0 : doc.version );
    if ( !entry.part ) this.note( entry.collection , entry.id );
  }

  // The documents as they are now, for reconcile to merge with.
  async fetchConflicts( entries ) {
    const rows = await this.client.fetchDocs( entries.map( ( entry ) => ( { collection: entry.collection , id: entry.id } ) ) );
    await this.step( async ( tx ) => {
      const at = await tx.get( "meta" , "at" );
      for ( const [ index , entry ] of entries.entries() ) {
        const now = await tx.get( "outbox" , entry.n );
        if ( now ) await tx.put( "outbox" , entry.n , { ...now , sent: false } );
        if ( rows[ index ] ) await this.take( tx , rows[ index ] , at.round );
        else await tx.delete( "docs" , entry.key );
      }
    } );
  }

  // Writes sealed with keys that were rotated since: opened with the old keys
  // while they are still at hand, and sealed with the new.
  async sealAgain( entries , refused ) {
    const texts = new Map();
    for ( const entry of entries ) {
      try {
        texts.set( entry.n , entry.part ? await this.openPart( entry ) : JSON.stringify( await this.valueOf( entry.collection , entry.id , entry.body ) ) );
      } catch ( error ) {
        if ( error.status !== undefined || !error.code ) throw error;
        await this.refuse( entry , error.code , refused );
      }
    }
    this.client.forgetKeys();
    await this.refreshFolders();
    for ( const entry of entries ) {
      if ( !texts.has( entry.n ) ) continue;
      const body = await this.client.sealBody( entry.collection , entry.id , texts.get( entry.n ) );
      if ( !entry.part ) this.remember( body , texts.get( entry.n ) );
      await this.step( async ( tx ) => {
        const now = await tx.get( "outbox" , entry.n );
        if ( !now ) return;
        if ( entry.part ) await tx.put( "files" , entry.id , { id: entry.id , body: body , uploaded: false } );
        await tx.put( "outbox" , entry.n , { ...now , sent: false , body: entry.part ? undefined : body } );
      } );
    }
  }

  async openPart( entry ) {
    const held = await this.store.change( ( tx ) => tx.get( "files" , entry.id ) );
    if ( !held ) throw DocsCrypto.fail( "missing" );
    return DocsCrypto.openCollectionBytes( await this.client.openingKey( entry.collection , held.body ) , entry.id , held.body );
  }
}
