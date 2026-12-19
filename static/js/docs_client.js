// What a page needs to read and write an account's documents, and nothing of a
// screen: finding each collection's keys, sealing and opening bodies, giving
// new collections their keys, sharing, and rotating. docs.js builds the
// Documents screen on it. Another app can use it as it is, with
// docs_crypto.js and vendor/sodium.js; README.md, "Using the browser client in
// another app", shows how.
//
// The server only ever sees what DocsCrypto sealed. The keys live in this
// object and nowhere else: not in storage, not in a URL.
//
// Every collection has its own keys (README.md, "Crypto format"), kept in a
// lockbox beside it that its parent's keys open (the master key's, at the
// top level). keyFor finds them, giving a collection keys the first time
// something is written to it.
//
// What is sealed is sealed once: sealBody draws a new nonce every time, so a
// write that may have to be sent again keeps the body it got and sends that
// same one, which is how the server knows it for the same write.

// The account's folders, fetched from the server and kept until refresh. The
// Documents screen has its own (docs_tree.js), which also draws them.
class DocsFolders {
  constructor( api ) {
    this.api = api;
    this.folders = new Map();
    this.page = null;
  }

  async refresh() {
    const folders = new Map();
    let page = null;
    for ( let offset = 0; offset !== null && offset !== undefined; offset = page.next ) {
      page = await this.api.allCollections( offset , 1000 );
      page.collections.forEach( ( entry ) => folders.set( entry.id , entry ) );
    }
    this.folders = folders;
    // The last page also carries the server's limits (max_batch and so on).
    this.page = page;
  }

  get( id ) {
    return this.folders.get( id ) || null;
  }

  // id and everything under it, parents first, each once, however the server
  // says they are nested.
  subtree( id ) {
    if ( !this.get( id ) ) return [];
    const order = [ id ];
    const seen = new Set( order );
    for ( let at = 0; at < order.length; at++ ) {
      for ( const folder of this.folders.values() ) {
        if ( folder.parent !== order[ at ] || seen.has( folder.id ) ) continue;
        seen.add( folder.id );
        order.push( folder.id );
      }
    }
    return order;
  }
}

class DocsClient {
  // api: how to reach the server. Each method answers the route's JSON, and
  // throws an Error with status and payload (the JSON) when it refuses:
  //   allCollections( offset , limit )      GET  /api/collections
  //   createCollection( change )            POST /api/collections
  //   updateCollection( id , change )       POST /api/collections/<id>
  //   docs( id , offset , limit , bodies )  GET  /api/collections/<id>/docs
  //   setDoc( id , doc , body , version )   POST /api/collections/<id>/docs/<doc>
  //   deleteDoc( id , doc , version )       POST /api/collections/<id>/docs/<doc>/delete
  //   rotateCollection( id , locks )        POST /api/collections/<id>/rotate
  //   commitRotation( id )                  POST /api/collections/<id>/rotate/commit
  //   doc( id , doc )                       GET  /api/collections/<id>/docs/<doc>
  //   getDocs( refs )                       POST /api/docs/get
  //   batch( request )                      POST /api/docs/batch
  // docs_api.js has all of them ready made. Sealing and opening in folders that
  // have their keys needs only the first; updateDoc and the files need the last
  // three and setDoc.
  //
  // folders: the folder tree, { get( id ) , refresh() , subtree( id ) }; its
  // own DocsFolders when left out.
  //
  // ask( question , names ): answers whether the person agrees to
  // "keys_under_parent" ({ name , parent }: giving a folder keys that everyone
  // who can open its parent can open) or "write_shared" ({ name }: writing
  // with keys made through an access key). Left out, the answer is no.
  constructor( { api , folders , ask } ) {
    this.api = api;
    this.folders = folders || new DocsFolders( api );
    this.ask = ask || ( async () => false );
    // The master key, or null.
    this.key = null;
    // Opened with an access token: { key , api_key }, where key is the
    // collection's; null with the master key. Set it, then call holdScope.
    this.scope = null;
    // Collection keys opened so far: id -> DocsCrypto.collectionKey.
    this.folderKeys = new Map();
    // The new keys of collections whose keys are being rotated (next_lock),
    // opened so far: what they are written with until it is done.
    this.folderNextKeys = new Map();
    // Who this is: /api/me when signed in. Its scope and id name this
    // device's epoch memory (epochs) for the account.
    this.me = null;
    // The highest lockbox epochs this device has seen, by collection:
    // { lock , next }. Kept in IndexedDB (epochStore) so a reload remembers;
    // see checkLockEpoch.
    this.epochs = new Map();
    this.epochsFor = null;
    this.epochsLoading = null;
    // Folders the person said may be written into although their keys are
    // not the master key's (askShared): collection + "\n" + key id.
    this.sharedAllowed = new Set();
    // Which lockboxes carry the master key's owner tag (madeByShare).
    this.ownedLocks = null;
  }

  hasKey() {
    return this.key !== null || this.scope !== null;
  }

  // Whether the account may change nothing here: a viewer, or a browser
  // looking through a view link (me.viewing). The server refuses their
  // writes anyway; this keeps the buttons away.
  readOnly() {
    return !!this.me && ( !!this.me.viewing || this.me.role === "viewer" );
  }

  // Whether this client may write: with the master key unless read-only, and
  // with an access token only if it carries the write key.
  canWrite() {
    if ( this.readOnly() ) return false;
    return this.scope === null || DocsCrypto.canWrite( this.scope.key );
  }

  // collection's keys, from its lockbox. create: a collection without keys
  // gets them now (which needs write access to its parent), and one that
  // does not exist yet is made at the top level (master key only).
  // depth counts the folders walked up so far: a dishonest server's parent
  // cycle (A in B in A) would otherwise walk forever.
  //
  // create "share" also gives keys to a folder under a parent without
  // asking (prepareShare: sharing the parent is the point). Otherwise, with
  // the master key, a folder that sits under a parent and has no keys yet
  // gets them only once the person says so: where it sits is only the
  // server's word, and the new keys open for everyone the parent's open for.
  async keyFor( collection , create , depth = 0 ) {
    if ( this.folderKeys.has( collection ) ) return this.folderKeys.get( collection );
    if ( depth > 64 ) throw DocsCrypto.fail( "corrupt" );
    await this.loadEpochs();
    let folder = this.folders.get( collection );
    if ( !folder ) {
      await this.folders.refresh();
      folder = this.folders.get( collection );
    }
    if ( !folder ) {
      if ( !create || !this.key ) throw DocsCrypto.fail( "no_folder" );
      return this.createTopLevel( collection );
    }
    // Given its first keys by a rotation still under way: those are its
    // new keys (nextKeyFor), and it has no others.
    if ( !folder.lock && folder.next_lock ) throw DocsCrypto.fail( "rotating" );
    if ( !folder.lock && create && create !== "share" && this.key && folder.parent !== "" ) {
      const parent = this.folders.get( folder.parent );
      const asked = { name: folder.name , parent: parent ? parent.name : folder.parent };
      if ( !( await this.ask( "keys_under_parent" , asked ) ) ) throw DocsCrypto.fail( "cancelled" );
    }
    const holder = await this.holderFor( folder.parent , create , depth + 1 );
    let key;
    if ( folder.lock ) {
      key = DocsCrypto.openLock( folder.lock , collection , holder );
      key.owned = this.ownedUnder( holder , folder.lock , collection );
      await this.checkLockEpoch( folder , key , depth );
    } else {
      if ( !create ) throw DocsCrypto.fail( "corrupt" );
      key = DocsCrypto.generateCollectionKey( collection , this.freshEpoch( collection ) );
      // Tagged as the owner's only at the top level, as the Go client does:
      // under a parent, a folder with no lockbox could be anyone's who holds
      // the parent's keys. Asked about above, so writing there asks no more.
      const own = folder.parent === "" ? this.ownTag( key ) : "";
      key.owned = own !== "";
      if ( !key.owned ) this.sharedAllowed.add( collection + "\n" + DocsCrypto.b64( key.id ) );
      try {
        const done = await this.api.updateCollection( collection , { lock: DocsCrypto.sealLock( key , holder , null , null , own ) } );
        folder.lock = done.lock;
      } catch ( error ) {
        if ( !( error.payload && error.payload.error === "lock_exists" ) ) throw error;
        // Someone else gave it keys first: use theirs.
        await this.folders.refresh();
        const now = this.folders.get( collection );
        key = DocsCrypto.openLock( now.lock , collection , holder );
        key.owned = this.ownedUnder( holder , now.lock , collection );
        await this.checkLockEpoch( now , key , depth );
      }
      await this.noteEpoch( collection , "lock" , key.epoch );
    }
    this.folderKeys.set( collection , key );
    return key;
  }

  // Whether keys opened from lock (collection's) are the account's own: the
  // lockbox carries the master key's owner tag, and so does every lockbox
  // above it (holder is the master key, or keys that are owned). False
  // without the master key.
  ownedUnder( holder , lock , collection ) {
    if ( !this.key || !DocsCrypto.owns( this.key , lock , collection ) ) return false;
    return holder === this.key || holder.owned === true;
  }

  // ---- lockbox epochs (README.md, "Rotating keys") -------------------------
  //
  // Every lockbox carries a signed epoch, and a rotation's new lockbox one
  // more than the old. This device remembers the highest it has seen for
  // each collection, as a lock and as a next_lock, and refuses anything
  // below that, so a server cannot serve a lockbox from before a rotation
  // again once this device has seen the rotation. A device that never saw it
  // (new, or its storage cleared) cannot tell.

  // Account ids are only unique inside an instance, so an account is named
  // with its instance too: two instances served from one origin never share
  // what this device remembers. Epochs kept before instances, under
  // "user:<id>" alone, are not read: they could be any instance's now, so
  // this device starts as a new one would.
  epochAccount() {
    if ( this.scope ) return "token:" + DocsCrypto.b64( this.scope.key.id );
    if ( !this.me || this.me.id === undefined || !this.me.scope ) return null;
    return "user:" + this.me.scope + ":" + this.me.id;
  }

  epochKey( collection ) {
    return this.epochAccount() + "\n" + collection;
  }

  // The epoch store: one IndexedDB object store, or null where there is
  // none (memory only then).
  async epochStore() {
    if ( this.epochDb !== undefined ) return this.epochDb;
    this.epochDb = await new Promise( ( resolve ) => {
      try {
        const request = indexedDB.open( "e2eedb-epochs" , 1 );
        request.onupgradeneeded = () => request.result.createObjectStore( "epochs" );
        request.onsuccess = () => resolve( request.result );
        request.onerror = () => resolve( null );
        request.onblocked = () => resolve( null );
      } catch ( error ) {
        resolve( null );
      }
    } );
    return this.epochDb;
  }

  // Reads what this device remembers for the account, once per account.
  async loadEpochs() {
    const account = this.epochAccount();
    if ( account === null || this.epochsFor === account ) return;
    if ( this.epochsLoading && this.epochsLoading.account === account ) return this.epochsLoading.done;
    const done = ( async () => {
      const found = new Map();
      const db = await this.epochStore();
      if ( db ) {
        await new Promise( ( resolve ) => {
          try {
            const range = IDBKeyRange.bound( account + "\n" , account + "\n\uffff" );
            const request = db.transaction( "epochs" , "readonly" ).objectStore( "epochs" ).openCursor( range );
            request.onsuccess = () => {
              const cursor = request.result;
              if ( !cursor ) return resolve();
              found.set( String( cursor.key ).slice( account.length + 1 ) , cursor.value );
              cursor.continue();
            };
            request.onerror = () => resolve();
          } catch ( error ) {
            resolve();
          }
        } );
      }
      // Anything seen while loading stays.
      for ( const [ collection , seen ] of this.epochs ) {
        const had = found.get( collection ) || { lock: 0 , next: 0 };
        found.set( collection , { lock: Math.max( had.lock || 0 , seen.lock || 0 ) , next: Math.max( had.next || 0 , seen.next || 0 ) } );
      }
      this.epochs = found;
      this.epochsFor = account;
    } )();
    this.epochsLoading = { account: account , done: done };
    return done;
  }

  epochOf( collection ) {
    const seen = this.epochs.get( collection ) || {};
    return { lock: seen.lock || 0 , next: seen.next || 0 };
  }

  // Remembers that collection had a lockbox (kind "lock" or "next") at epoch.
  async noteEpoch( collection , kind , epoch ) {
    const seen = this.epochOf( collection );
    if ( seen[ kind ] >= epoch ) return;
    seen[ kind ] = epoch;
    this.epochs.set( collection , seen );
    if ( this.epochAccount() === null ) return;
    const db = await this.epochStore();
    if ( !db ) return;
    await new Promise( ( resolve ) => {
      try {
        const done = db.transaction( "epochs" , "readwrite" );
        done.objectStore( "epochs" ).put( seen , this.epochKey( collection ) );
        done.oncomplete = () => resolve();
        done.onerror = () => resolve();
        done.onabort = () => resolve();
      } catch ( error ) {
        resolve();
      }
    } );
  }

  // An epoch for keys made now for collection: above any it has had here.
  freshEpoch( collection ) {
    const seen = this.epochOf( collection );
    return DocsCrypto.freshEpoch( Math.max( seen.lock , seen.next ) );
  }

  // Refuses keys opened from folder's lock when this device has seen newer:
  // a lock below the highest lock it saw, or below the highest next_lock it
  // saw unless that rotation is still shown as under way (a next_lock one
  // epoch on, which opens). Then remembers it.
  async checkLockEpoch( folder , key , depth ) {
    const seen = this.epochOf( folder.id );
    if ( key.epoch < seen.lock ) throw DocsCrypto.fail( "rolled_back" );
    if ( key.epoch < seen.next ) {
      const next = folder.next_lock ? await this.nextKeyFor( folder.id , depth ) : null;
      if ( !next || next.epoch !== key.epoch + 1 ) throw DocsCrypto.fail( "rolled_back" );
    }
    await this.noteEpoch( folder.id , "lock" , key.epoch );
  }

  // Forget this device: drops every epoch this device remembers, for every
  // account.
  async forgetDevice() {
    this.epochs = new Map();
    this.epochsFor = null;
    this.epochsLoading = null;
    const db = await this.epochStore();
    if ( !db ) return;
    await new Promise( ( resolve ) => {
      try {
        const done = db.transaction( "epochs" , "readwrite" );
        done.objectStore( "epochs" ).clear();
        done.oncomplete = () => resolve();
        done.onerror = () => resolve();
      } catch ( error ) {
        resolve();
      }
    } );
  }

  // collection's new keys while its keys are being rotated, from its
  // next_lock; null when they are not. They are wrapped for the parent's new
  // keys when the parent is being rotated too, else for its keys.
  async nextKeyFor( collection , depth = 0 ) {
    if ( this.folderNextKeys.has( collection ) ) return this.folderNextKeys.get( collection );
    if ( depth > 64 ) throw DocsCrypto.fail( "corrupt" );
    const folder = this.folders.get( collection );
    if ( !folder || !folder.next_lock ) return null;
    const parent = folder.parent === "" ? null : this.folders.get( folder.parent );
    await this.loadEpochs();
    const holder = parent && parent.next_lock ? await this.nextKeyFor( parent.id , depth + 1 ) : await this.holderFor( folder.parent , false , depth + 1 );
    const key = DocsCrypto.openLock( folder.next_lock , collection , holder );
    key.owned = this.ownedUnder( holder , folder.next_lock , collection );
    // A next_lock below one already seen is an older rotation's.
    const seen = this.epochOf( collection );
    if ( key.epoch < seen.next || key.epoch < seen.lock ) throw DocsCrypto.fail( "rolled_back" );
    await this.noteEpoch( collection , "next" , key.epoch );
    this.folderNextKeys.set( collection , key );
    return key;
  }

  // Forgets every collection key opened, for when they may have been
  // rotated. With an access token, its own collection's stay: they came
  // with it.
  forgetKeys() {
    this.folderKeys.clear();
    this.folderNextKeys.clear();
    this.holdScope();
  }

  // An access token's own collection: its keys are the token's, so there is no
  // lockbox to open for them.
  holdScope() {
    if ( this.scope ) this.folderKeys.set( this.scope.key.collection , this.scope.key );
  }

  // The keys that open a collection envelope in collection: the ones it
  // names, old or new. Keys it names that are not held may have been rotated
  // in since, so the tree is fetched again once before it is wrong_key.
  async openingKey( collection , body ) {
    const named = DocsCrypto.envelopeKeyId( body );
    const matching = () => [ this.folderNextKeys.get( collection ) , this.folderKeys.get( collection ) ]
      .find( ( key ) => key && DocsCrypto.b64( key.id ) === named );
    let key = matching();
    if ( key ) return key;
    await this.loadKeys( collection );
    key = matching();
    if ( key ) return key;
    this.forgetKeys();
    await this.folders.refresh();
    await this.loadKeys( collection );
    key = matching();
    if ( !key ) throw DocsCrypto.fail( "wrong_key" );
    return key;
  }

  // Opens what collection has: its keys and, mid-rotation, its new ones.
  async loadKeys( collection ) {
    await this.nextKeyFor( collection );
    const folder = this.folders.get( collection );
    if ( folder && folder.lock ) await this.keyFor( collection , false );
  }

  // What wraps a collection under parent: the master key at the top level,
  // otherwise parent's keys.
  async holderFor( parent , create , depth = 0 ) {
    if ( parent !== "" ) return this.keyFor( parent , create , depth );
    if ( !this.key ) throw DocsCrypto.fail( "wrong_key" );
    return this.key;
  }

  // A lockbox for a new collection id under parent, and its keys. null when
  // there is no key to make one with: it gets keys when first written to.
  async newLock( id , parent ) {
    if ( !this.hasKey() ) return null;
    await this.loadEpochs();
    const holder = await this.holderFor( parent , true );
    const key = DocsCrypto.generateCollectionKey( id , this.freshEpoch( id ) );
    // The owner tag only under keys that are the account's own: a folder
    // made inside one an access key made stays the sharee's side.
    key.owned = !!this.key && ( holder === this.key || holder.owned === true );
    await this.noteEpoch( id , "lock" , key.epoch );
    return { key: key , lock: DocsCrypto.sealLock( key , holder , null , null , key.owned ? this.ownTag( key ) : "" ) };
  }

  // The owner tag for keys made here, "" without the master key.
  ownTag( key ) {
    return this.key ? DocsCrypto.ownTag( this.key , key.collection , key.id ) : "";
  }

  // Whether folder's keys were made through an access token rather than with
  // the master key: its lockbox, or one above it, has no owner tag. Only the
  // master key can tell; false without it, and for a folder with no keys
  // yet.
  madeByShare( folder ) {
    if ( !this.key || !( folder.lock || folder.next_lock ) ) return false;
    if ( !this.ownedLocks ) this.ownedLocks = new Map();
    const owns = ( at ) => {
      const lock = at.lock || at.next_lock || "";
      const cached = at.id + "\n" + lock;
      if ( !this.ownedLocks.has( cached ) ) this.ownedLocks.set( cached , lock !== "" && DocsCrypto.owns( this.key , lock , at.id ) );
      return this.ownedLocks.get( cached );
    };
    for ( let at = folder , steps = 0; at; at = at.parent === "" ? null : this.folders.get( at.parent ) , steps++ ) {
      if ( steps > 64 || !owns( at ) ) return true;
    }
    return false;
  }

  // A top-level collection with keys, named after its id (or "id (2)"...).
  async createTopLevel( id ) {
    await this.loadEpochs();
    const key = DocsCrypto.generateCollectionKey( id , this.freshEpoch( id ) );
    key.owned = true;
    await this.noteEpoch( id , "lock" , key.epoch );
    const lock = DocsCrypto.sealLock( key , this.key , null , null , this.ownTag( key ) );
    for ( let n = 1; ; n++ ) {
      try {
        await this.api.createCollection( { id: id , name: n === 1 ? id : id + " (" + n + ")" , lock: lock } );
        break;
      } catch ( error ) {
        if ( !( error.payload && error.payload.error === "name_taken" ) || n > 50 ) throw error;
      }
    }
    await this.folders.refresh();
    this.folderKeys.set( id , key );
    return key;
  }

  // A collection's lockbox wrapped again for a new parent, for a move. null
  // when it has none (nothing to re-wrap).
  async rewrapLock( id , parent ) {
    const folder = this.folders.get( id );
    if ( !folder || !folder.lock ) return null;
    const key = await this.keyFor( id , false );
    // The owner tag goes along as it was: a move does not change who made
    // the keys.
    return DocsCrypto.sealLock( key , await this.holderFor( parent , true ) , null , null , DocsCrypto.lockOwn( folder.lock ) );
  }

  // A body (base64 envelope) in, JSON text out: a private envelope with the
  // master key, a collection envelope with the collection's keys.
  async openBody( collection , id , body ) {
    if ( DocsCrypto.envelopeKind( body ) === DocsCrypto.ENVELOPE_MASTER ) {
      if ( !this.key ) throw DocsCrypto.fail( "wrong_key" );
      return DocsCrypto.open( this.key , collection , id , body );
    }
    return DocsCrypto.openCollection( await this.openingKey( collection , body ) , id , body );
  }

  // JSON text in, a collection envelope sealed and signed for collection/id
  // out: with its new keys while they are being rotated.
  //
  // With the master key, a folder whose keys are not the account's own
  // (made through an access key, or under one) is written to only once the
  // person says so, as the Go client needs AllowShared: whoever made those
  // keys reads what is written with them.
  async sealBody( collection , id , text ) {
    const key = ( await this.nextKeyFor( collection ) ) || ( await this.keyFor( collection , true ) );
    await this.askShared( collection , key );
    return DocsCrypto.sealCollection( key , id , text );
  }

  async askShared( collection , key ) {
    if ( !this.key || key.owned ) return;
    const allowed = collection + "\n" + DocsCrypto.b64( key.id );
    if ( this.sharedAllowed.has( allowed ) ) return;
    const folder = this.folders.get( collection );
    if ( !( await this.ask( "write_shared" , { name: folder ? folder.name : collection } ) ) ) throw DocsCrypto.fail( "cancelled" );
    this.sharedAllowed.add( allowed );
  }

  // Runs send( sealed ) with text sealed for collection/id, and once more
  // with freshly fetched keys if the server says they were rotated since
  // (stale_key).
  async sealAndSend( collection , id , text , send ) {
    try {
      return await send( await this.sealBody( collection , id , text ) );
    } catch ( error ) {
      if ( !( error.status === 409 && error.payload && error.payload.error === "stale_key" ) ) throw error;
      this.forgetKeys();
      await this.folders.refresh();
      return send( await this.sealBody( collection , id , text ) );
    }
  }

  // ---- sharing and rotating -------------------------------------------------

  // Gives id, and every collection under it, keys, and seals any private
  // envelope (which only the master key opens) again as a collection
  // envelope. Answers id's keys.
  //
  // A folder in it whose keys are not the account's own, or that has none
  // yet, could be one the server only says is in there: its private
  // envelopes are not sealed for the sharee, and sharing stops, naming it.
  async prepareShare( id ) {
    const order = this.folders.subtree( id );
    for ( const at of order ) {
      const folder = this.folders.get( at );
      const owned = folder.lock ? ( await this.keyFor( at , false ) ).owned : false;
      if ( !owned && ( await this.hasPrivate( at ) ) ) {
        const error = new Error( "share_not_owned" );
        error.code = "share_not_owned";
        error.folder = folder;
        throw error;
      }
    }
    for ( const at of order ) {
      const key = await this.keyFor( at , "share" );
      let offset = 0;
      while ( offset !== null && offset !== undefined ) {
        const page = await this.api.docs( at , offset , 200 , true );
        for ( const row of page.docs ) {
          if ( DocsCrypto.envelopeKind( row.body ) !== DocsCrypto.ENVELOPE_MASTER ) continue;
          const text = DocsCrypto.open( this.key , at , row.id , row.body );
          try {
            await this.api.setDoc( at , row.id , DocsCrypto.sealCollection( key , row.id , text ) , row.version );
          } catch ( error ) {
            // Written meanwhile, and so already a collection envelope.
            if ( error.status !== 409 ) throw error;
          }
        }
        offset = page.next;
      }
    }
    return this.keyFor( id , false );
  }

  // Whether collection holds a private envelope.
  async hasPrivate( collection ) {
    let offset = 0;
    while ( offset !== null && offset !== undefined ) {
      const page = await this.api.docs( collection , offset , 200 , true );
      if ( page.docs.some( ( row ) => DocsCrypto.envelopeKind( row.body ) === DocsCrypto.ENVELOPE_MASTER ) ) return true;
      offset = page.next;
    }
    return false;
  }
  // The rotation itself, as client.RotateKeys does it: new lockboxes,
  // parents first (or the ones a rotation already under way staged), every
  // collection envelope sealed again with the new keys, then the switch.
  // Answers { folders , docs , revoked , dropped , broken } (how many).
  //
  // Nothing an access key could plant in the subtree stops it: a folder
  // whose lockbox does not open gets new keys as if it had none (broken),
  // and a collection envelope no key opens is deleted (dropped). A lockbox
  // from before a rotation this device has seen ("rolled_back") still
  // stops it.
  async rotateKeys( id ) {
    this.forgetKeys();
    await this.folders.refresh();
    const order = this.folders.subtree( id );
    const olds = new Map();
    const news = new Map();
    const staged = [];
    let broken = 0;
    for ( const at of order ) {
      const folder = this.folders.get( at );
      if ( folder.lock ) {
        try {
          olds.set( at , await this.keyFor( at , false ) );
        } catch ( error ) {
          // Its lockbox (or one above it) does not open: new keys as if it
          // had none. What the old ones sealed opens for nobody, and the
          // reseal pass drops it.
          if ( error.code !== "corrupt" && error.code !== "wrong_key" ) throw error;
          broken++;
        }
      }
      if ( folder.next_lock ) {
        news.set( at , await this.nextKeyFor( at ) );
        continue;
      }
      const holder = at === id ? await this.holderFor( folder.parent , false ) : news.get( folder.parent );
      // One epoch on from the keys they replace.
      const old = olds.get( at );
      if ( old && old.epoch >= DocsCrypto.MAX_EPOCH ) throw DocsCrypto.fail( "corrupt" );
      const key = DocsCrypto.generateCollectionKey( at , old ? old.epoch + 1 : this.freshEpoch( at ) );
      // The owner tag stays as it was: keys a sharee made are not the
      // account's, rotated or not. A folder with no keys yet gets it only
      // at the top level, as when it is first given keys.
      const tagged = folder.lock ? DocsCrypto.owns( this.key , folder.lock , at ) : folder.parent === "";
      key.owned = tagged && ( holder === this.key || holder.owned === true );
      news.set( at , key );
      staged.push( [ at , DocsCrypto.sealLock( key , holder , null , null , tagged ? this.ownTag( key ) : "" ) ] );
    }
    let revoked = 0;
    for ( let start = 0; start < staged.length; start += 200 ) {
      const reply = await this.api.rotateCollection( id , Object.fromEntries( staged.slice( start , start + 200 ) ) );
      revoked += ( reply.revoked || [] ).length;
    }
    // Staged: a lockbox from before this rotation, on its own, is old now.
    for ( const [ at , key ] of news ) {
      this.folderNextKeys.set( at , key );
      await this.noteEpoch( at , "next" , key.epoch );
    }
    let docs = 0 , dropped = 0;
    for ( let pass = 0; ; pass++ ) {
      for ( const at of order ) {
        const done = await this.reseal( at , olds.get( at ) , news.get( at ) );
        docs += done.sealed;
        dropped += done.dropped;
      }
      try {
        const done = await this.api.commitRotation( id );
        // Done: from now on only the new lockboxes are good here.
        for ( const [ at , key ] of news ) await this.noteEpoch( at , "lock" , key.epoch );
        this.forgetKeys();
        await this.folders.refresh();
        return { folders: done.collections.length , docs: docs , revoked: revoked , dropped: dropped , broken: broken };
      } catch ( error ) {
        // Something changed under this pass: the next one picks it up.
        if ( !( error.status === 409 && error.payload && error.payload.error === "rotate_incomplete" ) || pass >= 3 ) throw error;
      }
    }
  }

  // Seals every collection envelope in collection that next did not seal
  // again with next, each only if it has not changed since it was read.
  // One no key opens (sealed with neither old nor next, or failing its
  // signature) is deleted instead, if unchanged: no reader accepts it, and
  // the commit waits for every envelope to name next. Answers
  // { sealed , dropped } (how many).
  async reseal( collection , old , next ) {
    const next_id = DocsCrypto.b64( next.id );
    let count = 0 , dropped = 0;
    let offset = 0;
    while ( offset !== null && offset !== undefined ) {
      const page = await this.api.docs( collection , offset , 200 , true );
      for ( const row of page.docs ) {
        if ( row.collection && row.collection !== collection ) throw DocsCrypto.fail( "corrupt" );
        if ( DocsCrypto.envelopeKind( row.body ) !== DocsCrypto.ENVELOPE_COLLECTION ) continue;
        const named = DocsCrypto.envelopeKeyId( row.body );
        if ( named === next_id ) continue;
        let text = null;
        if ( old && named === DocsCrypto.b64( old.id ) ) {
          try {
            text = DocsCrypto.openCollectionBytes( old , row.id , row.body );
          } catch ( error ) {
            if ( error.code !== "corrupt" ) throw error;
          }
        }
        try {
          if ( text === null ) {
            await this.api.deleteDoc( collection , row.id , row.version );
            dropped++;
          } else {
            await this.api.setDoc( collection , row.id , DocsCrypto.sealCollection( next , row.id , text ) , row.version );
            count++;
          }
        } catch ( error ) {
          // Changed or deleted meanwhile: the next pass looks again.
          if ( error.status !== 409 && error.status !== 404 ) throw error;
        }
      }
      offset = page.next;
    }
    return { sealed: count , dropped: dropped };
  }

  // ---- whole documents ------------------------------------------------------

  // A document as { value , version , updated_at }, or null when there is none.
  async readDoc( collection , id ) {
    let row;
    try {
      row = await this.api.doc( collection , id );
    } catch ( error ) {
      if ( error.status === 404 ) return null;
      throw error;
    }
    return { value: JSON.parse( await this.openBody( collection , id , row.body ) ) , version: row.version , updated_at: row.updated_at };
  }

  // Seals and writes value. version: 0 only if there is none yet, n only over
  // version n; left out, whatever is there.
  async writeDoc( collection , id , value , version ) {
    return this.sealAndSend( collection , id , JSON.stringify( value ) , ( body ) => this.api.setDoc( collection , id , body , version ) );
  }

  // Reads a document, runs change( value ) on it (null when there is none),
  // and writes what it answers, starting over with the newer document whenever
  // someone else wrote in between, so no edit is lost. change may run several
  // times. Answering undefined leaves the document as it is.
  async updateDoc( collection , id , change ) {
    for ( let attempt = 0; ; attempt++ ) {
      const now = await this.readDoc( collection , id );
      const value = await change( now ? now.value : null );
      if ( value === undefined ) return now;
      try {
        const done = await this.writeDoc( collection , id , value , now ? now.version : 0 );
        return { value: value , version: done.version , updated_at: done.updated_at };
      } catch ( error ) {
        if ( !( error.payload && error.payload.error === "version_conflict" ) || attempt >= 20 ) throw error;
        await new Promise( ( resolve ) => setTimeout( resolve , Math.random() * 25 * ( attempt + 1 ) ) );
      }
    }
  }

  // ---- files (README.md, "Files") -------------------------------------------
  //
  // A file is cut into parts, each sealed as a document of its own, and
  // described by a small object to keep in the document it belongs to:
  // { file , collection , size , part , hash , name , type }.

  partIds( file ) {
    const whole = ( n ) => Number.isSafeInteger( n ) && n >= 0;
    if ( !file || !/^[A-Za-z0-9_-]{1,64}$/.test( file.file || "" ) || !whole( file.size ) || !whole( file.part ) || file.part < 1 || file.size / file.part > 1 << 20 ) throw DocsCrypto.fail( "corrupt" );
    return Array.from( { length: Math.ceil( file.size / file.part ) } , ( _ , at ) => DocsClient.FILE_PART + file.file + "_" + at );
  }

  // Cuts content (a Blob, File, ArrayBuffer or Uint8Array) up and hands
  // keep( id , body , at , count ) each sealed part in turn. Answers the file's
  // description.
  async cutFile( collection , content , about , keep ) {
    const sodium = DocsCrypto.sodium;
    const blob = typeof content.arrayBuffer === "function";
    const bytes = blob ? null : new Uint8Array( content.buffer || content , content.byteOffset || 0 , content.byteLength );
    const file = { file: DocsCrypto.newId() , collection: collection , size: blob ? content.size : bytes.length , part: DocsClient.FILE_PART_BYTES };
    const named = Object.assign( { name: content.name , type: content.type } , about );
    if ( named.name ) file.name = named.name;
    if ( named.type ) file.type = named.type;
    const ids = this.partIds( file );
    const sum = sodium.crypto_generichash_init( null , 32 );
    for ( let at = 0; at < ids.length; at++ ) {
      const from = at * file.part , to = Math.min( from + file.part , file.size );
      const part = blob ? new Uint8Array( await content.slice( from , to ).arrayBuffer() ) : bytes.subarray( from , to );
      sodium.crypto_generichash_update( sum , part );
      await keep( ids[ at ] , await this.sealBody( collection , ids[ at ] , part ) , at , ids.length );
    }
    file.hash = DocsCrypto.b64( sodium.crypto_generichash_final( sum , 32 ) );
    return file;
  }

  // Opens a file's parts, asking take( ids ) for a few sealed bodies at a time
  // (in order), and checks the whole. Answers its bytes.
  async joinFile( file , take ) {
    const sodium = DocsCrypto.sodium;
    const ids = this.partIds( file );
    const sum = sodium.crypto_generichash_init( null , 32 );
    const parts = [];
    for ( let start = 0; start < ids.length; start += DocsClient.FILES_AT_ONCE ) {
      const group = ids.slice( start , start + DocsClient.FILES_AT_ONCE );
      const bodies = await take( group );
      for ( let at = 0; at < group.length; at++ ) {
        if ( !bodies[ at ] ) throw DocsCrypto.fail( "missing" );
        const part = DocsCrypto.openCollectionBytes( await this.openingKey( file.collection , bodies[ at ] ) , group[ at ] , bodies[ at ] );
        if ( part.length !== Math.min( file.part , file.size - ( start + at ) * file.part ) ) throw DocsCrypto.fail( "corrupt" );
        sodium.crypto_generichash_update( sum , part );
        parts.push( part );
      }
    }
    if ( DocsCrypto.b64( sodium.crypto_generichash_final( sum , 32 ) ) !== file.hash ) throw DocsCrypto.fail( "corrupt" );
    const bytes = new Uint8Array( file.size );
    parts.forEach( ( part , at ) => bytes.set( part , at * file.part ) );
    return bytes;
  }

  // The sealed bodies of refs ({ collection , id }), in order; null for one
  // that is not there.
  async fetchBodies( refs ) {
    const rows = await this.fetchDocs( refs );
    return rows.map( ( row ) => ( row ? row.body : null ) );
  }

  // refs' documents still sealed, in order, null for one that is not there,
  // in as many requests as it takes.
  async fetchDocs( refs ) {
    const found = [];
    while ( found.length < refs.length ) {
      const asked = refs.slice( found.length , found.length + 100 );
      const reply = await this.api.getDocs( asked );
      if ( !reply.docs.length || reply.docs.length > asked.length ) throw DocsCrypto.fail( "corrupt" );
      reply.docs.forEach( ( row , at ) => {
        if ( row.collection !== asked[ at ].collection || row.id !== asked[ at ].id ) throw DocsCrypto.fail( "corrupt" );
        found.push( row.doc || null );
      } );
    }
    return found;
  }

  // Encrypts and uploads a file. about: { name , type }, a File's own when left
  // out. progress( done , count ) counts parts. If it fails, what was uploaded
  // is deleted again.
  async putFile( collection , content , about , progress ) {
    const sent = [];
    try {
      return await this.cutFile( collection , content , about , async ( id , body , at , count ) => {
        sent.push( id );
        await this.api.setDoc( collection , id , body , 0 );
        if ( progress ) progress( at + 1 , count );
      } );
    } catch ( error ) {
      try { await this.dropParts( collection , sent ); } catch ( again ) { /* the first failure is the one to tell */ }
      throw error;
    }
  }

  // A file's bytes: new Blob( [ bytes ] , { type: file.type } ) shows it.
  async getFile( file , progress ) {
    let done = 0;
    const count = this.partIds( file ).length;
    return this.joinFile( file , async ( ids ) => {
      const bodies = await this.fetchBodies( ids.map( ( id ) => ( { collection: file.collection , id: id } ) ) );
      done += ids.length;
      if ( progress ) progress( done , count );
      return bodies;
    } );
  }

  // Deletes a file. Deleting the document that describes it does not, so do
  // both. Parts already gone are fine.
  async deleteFile( file ) {
    await this.dropParts( file.collection , this.partIds( file ) );
  }

  async dropParts( collection , ids ) {
    for ( let start = 0; start < ids.length; start += 100 ) {
      const ops = ids.slice( start , start + 100 ).map( ( id ) => ( { op: "delete" , collection: collection , id: id } ) );
      const reply = await this.api.batch( { ops: ops } );
      const refused = reply.results.find( ( result ) => result.status !== 200 && result.status !== 404 );
      if ( refused ) throw Object.assign( new Error( refused.error ) , { status: refused.status , payload: refused } );
    }
  }
}

// Starts the id of every file part: FILE_PART , the file's id , "_" , its
// number. The change feed names parts and never carries them.
DocsClient.FILE_PART = "_file_";
// How much of a file one part holds: two fit in a request at the server's
// default limits.
DocsClient.FILE_PART_BYTES = 360000;
DocsClient.FILES_AT_ONCE = 16;
