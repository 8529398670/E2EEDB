#!/usr/bin/env node
// Runs static/js/docs_sync.js, docs_api.js and docs_client.js against a real
// server, as two people's devices would: edits offline, answers that are
// lost, edits that meet, deletes, files, a restored backup, rotated keys.
// Only the network is interfered with.
//
// The tests run it (server/routes/live_test.go) with a server of their own:
//   node scripts/check_docs_sync.js <base> <api key> <master key> <access token for "shared">
const fs = require( "fs" );
const path = require( "path" );
const vm = require( "vm" );

const [ base , api_key , master , token ] = process.argv.slice( 2 );
if ( !token ) {
  console.error( "usage: check_docs_sync.js <base> <api key> <master key> <access token>" );
  process.exit( 2 );
}
const root = path.join( __dirname , ".." );
const module_object = { instantiateWasm() { module_object.onAbort( "no WebAssembly" ); return {}; } };
const page = { libsodium_mod: module_object , crypto: require( "crypto" ).webcrypto , TextDecoder , console , AbortController , setTimeout , clearTimeout , setInterval , clearInterval };
page.self = page;
vm.createContext( page );
const Bytes = vm.runInContext( "Uint8Array" , page );
page.TextEncoder = class { encode( text ) { return new Bytes( Buffer.from( text , "utf8" ) ); } };
const load = ( file , ...names ) => vm.runInContext( fs.readFileSync( path.join( root , "static" , file ) , "utf8" ) + names.map( ( name ) => "\nglobalThis." + name + " = " + name + ";" ).join( "" ) , page );
load( "vendor/sodium.js" );
load( "js/docs_crypto.js" , "DocsCrypto" );
load( "js/docs_client.js" , "DocsClient" );
load( "js/docs_api.js" , "DocsApi" );
load( "js/docs_sync.js" , "DocsSync" , "SyncMemory" );

let failed = 0;
function check( name , ok , more ) {
  if ( ok ) return;
  failed += 1;
  console.error( "FAIL " + name + ( more === undefined ? "" : " " + JSON.stringify( more ) ) );
}
const refused = async ( promise ) => { try { await promise; return ""; } catch ( error ) { return error.code || error.message; } };
const until = async ( what , is ) => {
  for ( let n = 0; n < 300; n++ ) {
    if ( await is() ) return;
    await new Promise( ( resolve ) => setTimeout( resolve , 20 ) );
  }
  check( what , false );
};

page.sodium.ready.then( async () => {
  const { DocsCrypto , DocsClient , DocsApi , DocsSync , SyncMemory } = page;
  DocsCrypto.sodium = page.sodium;

  // One device: its own network, which a test can cut (down), have carry one
  // batch and go down before the answer (lose), or lose one batch on the way
  // there (eat).
  const device = async ( options = {} ) => {
    const net = { down: false , lose: false , eat: false , sent: [] };
    const send = async ( url , init ) => {
      const what = init.method ? init.method + " " + url.slice( base.length ).split( "?" )[ 0 ] : "stream";
      if ( net.down ) throw new Error( "down" );
      net.sent.push( { what: what , body: init.body } );
      const batch = what === "POST /api/docs/batch";
      if ( net.eat && batch ) { net.eat = false; net.down = true; throw new Error( "lost" ); }
      const response = await fetch( url , init );
      if ( net.lose && batch ) { net.lose = false; net.down = true; await response.text(); throw new Error( "lost" ); }
      return response;
    };
    const parsed = options.owner ? null : DocsCrypto.parseToken( token );
    const api = new DocsApi( { base: base , key: parsed ? parsed.api_key : api_key , fetch: send , retries: options.retries || 0 } );
    api.firstWait = 5;
    if ( !options.live ) api.stream = null;
    const client = new DocsClient( { api: api , ask: async () => true } );
    if ( parsed ) { client.scope = parsed; client.holdScope(); } else client.key = DocsCrypto.parseKey( master );
    const conflicts = [];
    const store = options.store || new SyncMemory();
    const sync = new DocsSync( { client: client , store: store , merge: options.merge , only: options.only } );
    sync.on( "conflict" , ( edit ) => conflicts.push( edit ) );
    await sync.start();
    await sync.sync();
    return { net , api , client , sync , store , conflicts };
  };
  const value = async ( at , id ) => { const found = await at.sync.get( "shared" , id ); return found && found.value; };
  const batches = ( at ) => at.net.sent.filter( ( each ) => each.what === "POST /api/docs/batch" );

  const ann = await device() , bob = await device();
  check( "starts idle" , ( await ann.sync.status() ).state === "idle" , await ann.sync.status() );

  // There and back, and readable at once on this side.
  await ann.sync.put( "shared" , "v" , { name: "Kim" , size: 4 , tags: [ "a" ] } );
  check( "here at once" , ( await value( ann , "v" ) ).name === "Kim" );
  await ann.sync.sync();
  check( "nothing left waiting" , ( await ann.sync.pending() ).length === 0 , await ann.sync.pending() );
  await bob.sync.sync();
  check( "there" , ( await value( bob , "v" ) ).size === 4 );

  // Offline on both sides, different fields: both edits live.
  ann.net.down = bob.net.down = true;
  await ann.sync.update( "shared" , "v" , ( now ) => ( { ...now , size: 5 } ) );
  await ann.sync.update( "shared" , "v" , ( now ) => ( { ...now , size: 6 } ) );
  await bob.sync.update( "shared" , "v" , ( now ) => ( { ...now , name: "Kim B" } ) );
  await ann.sync.put( "shared" , "new" , { made: "offline" } );
  await ann.sync.sync();
  let status = await ann.sync.status();
  check( "says it is offline" , status.state === "offline" && status.pending === 2 , status );
  check( "offline reads" , ( await value( ann , "v" ) ).size === 6 && ( await ann.sync.list( "shared" ) ).length === 2 );
  bob.net.down = false;
  await bob.sync.sync();
  ann.net.down = false;
  await ann.sync.sync();
  await bob.sync.sync();
  for ( const at of [ ann , bob ] ) check( "both edits" , JSON.stringify( await value( at , "v" ) ) === '{"name":"Kim B","size":6,"tags":["a"]}' , await value( at , "v" ) );
  check( "and no conflict to show" , ann.conflicts.length === 0 );
  check( "made offline, there" , ( await value( bob , "new" ) ).made === "offline" );

  // The same field: this side's stays, and the app is told of the other.
  await bob.sync.update( "shared" , "v" , ( now ) => ( { ...now , size: 7 } ) );
  await bob.sync.sync();
  await ann.sync.update( "shared" , "v" , ( now ) => ( { ...now , size: 8 } ) );
  await ann.sync.sync();
  check( "told of a clash" , ann.conflicts.length === 1 && ann.conflicts[ 0 ].clashes.join() === "size" && ann.conflicts[ 0 ].theirs.size === 7 , ann.conflicts );
  check( "this side's stays" , ( await value( ann , "v" ) ).size === 8 );
  await bob.sync.sync();

  // A form opened before someone else's change does not undo it.
  const form = await ann.sync.get( "shared" , "v" );
  await bob.sync.update( "shared" , "v" , ( now ) => ( { ...now , tags: [ "b" ] } ) );
  await bob.sync.sync();
  await ann.sync.sync();
  await ann.sync.put( "shared" , "v" , { ...form.value , size: 9 } , { from: form } );
  await ann.sync.sync();
  check( "an old form keeps the newer change" , JSON.stringify( await value( ann , "v" ) ) === '{"name":"Kim B","size":9,"tags":["b"]}' , await value( ann , "v" ) );

  // Lost on the way there, or only the answer lost: either way it lands once.
  for ( const how of [ "eat" , "lose" ] ) {
    ann.net[ how ] = true;
    ann.net.sent.length = 0;
    await ann.sync.put( "shared" , how , { n: 1 } );
    await ann.sync.sync();
    check( how + ": one waits for its answer" , ( await ann.sync.pending() ).length === 1 , await ann.sync.pending() );
    // Edited while nobody knows: it waits behind.
    await ann.sync.put( "shared" , how , { n: 2 } );
    check( how + ": the newer one waits behind" , ( await ann.sync.pending() ).length === 2 );
    ann.net.down = false;
    await ann.sync.sync();
    const bodies = batches( ann ).map( ( each ) => JSON.parse( each.body ).ops[ 0 ].body );
    check( how + ": the newer one landed after" , ( await ann.sync.pending() ).length === 0 && ( await value( ann , how ) ).n === 2 );
    check( how + ": never sealed twice" , new Set( bodies ).size === 2 && bodies.length === ( how === "eat" ? 3 : 2 ) , bodies.length );
    const now = await ann.api.doc( "shared" , how );
    check( how + ": written twice, no more" , now.version === now.seq , now );
    await bob.sync.sync();
    check( how + ": and there" , ( await value( bob , how ) ).n === 2 );
    check( how + ": no conflict" , ann.conflicts.length === 1 , ann.conflicts.length );
  }
  // Lost, and someone else wrote over it before it goes again.
  await ann.sync.put( "shared" , "once" , { n: 2 } );
  await ann.sync.sync();
  ann.net.lose = true;
  await ann.sync.update( "shared" , "once" , ( now ) => ( { ...now , a: 1 } ) );
  await ann.sync.sync();
  check( "still waiting" , ( await ann.sync.pending() ).length === 1 );
  await bob.sync.sync();
  await bob.sync.update( "shared" , "once" , ( now ) => ( { ...now , b: 1 } ) );
  await bob.sync.sync();
  await ann.sync.update( "shared" , "once" , ( now ) => ( { ...now , c: 1 } ) );
  ann.net.down = false;
  await ann.sync.sync();
  await bob.sync.sync();
  for ( const at of [ ann , bob ] ) check( "lost, overtaken, edited again" , DocsSync.same( await value( at , "once" ) , { n: 2 , a: 1 , b: 1 , c: 1 } ) , await value( at , "once" ) );

  // Deletes.
  await ann.sync.put( "shared" , "never" , {} );
  ann.net.down = true;
  await ann.sync.put( "shared" , "brief" , {} );
  await ann.sync.delete( "shared" , "brief" );
  check( "made and deleted offline never was" , !( await ann.sync.pending() ).some( ( entry ) => entry.id === "brief" ) );
  ann.net.down = false;
  await ann.sync.sync();
  ann.net.lose = true;
  await ann.sync.update( "shared" , "never" , () => ( { n: 1 } ) );
  await ann.sync.sync();
  await ann.sync.delete( "shared" , "never" );
  ann.net.down = false;
  await ann.sync.sync();
  check( "deleted behind a lost answer" , ( await ann.sync.pending() ).length === 0 && ( await value( ann , "never" ) ) === null && ( await refused( ann.api.doc( "shared" , "never" ) ) ) === "no such document" );
  await bob.sync.sync();
  await bob.sync.delete( "shared" , "new" );
  await bob.sync.sync();
  ann.conflicts.length = 0;
  await ann.sync.update( "shared" , "new" , ( now ) => ( { ...now , late: true } ) );
  await ann.sync.sync();
  check( "an old edit does not bring it back" , ( await value( ann , "new" ) ) === null && ann.conflicts.length === 1 && ann.conflicts[ 0 ].mine.late === true , ann.conflicts );
  await bob.sync.update( "shared" , "v" , ( now ) => ( { ...now , size: 10 } ) );
  await bob.sync.sync();
  await ann.sync.delete( "shared" , "v" );
  await ann.sync.sync();
  check( "a delete does not lose an edit" , ( await value( ann , "v" ) ).size === 10 );

  // Many at once go in few requests, and one refused does not hold the rest.
  ann.net.down = true;
  for ( let n = 0; n < 230; n++ ) await ann.sync.put( "shared" , "many" + n , { n: n , text: "x".repeat( 300 ) } );
  await ann.sync.put( "shared" , "huge" , { text: "x".repeat( 600000 ) } );
  ann.net.down = false;
  ann.net.sent.length = 0;
  await ann.sync.sync();
  let left = await ann.sync.pending();
  check( "in few requests" , batches( ann ).length <= 8 , batches( ann ).length );
  check( "only the one too big is left, saying why" , left.length === 1 && left[ 0 ].id === "huge" && left[ 0 ].error === "doc_too_large" , left );
  check( "counted" , ( await ann.sync.status() ).refused === 1 );
  await ann.sync.discard( "shared" , "huge" );
  check( "given up" , ( await ann.sync.pending() ).length === 0 && ( await value( ann , "huge" ) ) === null );
  await bob.sync.sync();
  check( "all there" , ( await bob.sync.list( "shared" ) ).filter( ( row ) => row.id.startsWith( "many" ) ).length === 230 );

  // Files: attached offline, opened elsewhere, kept, deleted.
  const photo = new Uint8Array( 900000 );
  for ( let at = 0; at < photo.length; at++ ) photo[ at ] = ( at * 31 + ( at >> 8 ) ) & 255;
  ann.net.down = true;
  const file = await ann.sync.putFile( "shared" , photo , { name: "cat.jpg" , type: "image/jpeg" } );
  await ann.sync.put( "shared" , "cat" , { photo: file } );
  check( "a file reads offline" , Buffer.compare( Buffer.from( await ann.sync.getFile( file ) ) , Buffer.from( photo ) ) === 0 );
  ann.net.down = false;
  ann.net.lose = true;
  await ann.sync.sync();
  ann.net.down = false;
  await ann.sync.sync();
  check( "a file uploads" , ( await ann.sync.pending() ).length === 0 , await ann.sync.pending() );
  await bob.sync.sync();
  const theirs = ( await value( bob , "cat" ) ).photo;
  check( "a file opens elsewhere" , Buffer.compare( Buffer.from( await bob.sync.getFile( theirs ) ) , Buffer.from( photo ) ) === 0 );
  bob.net.down = true;
  check( "and offline once opened" , ( await bob.sync.getFile( theirs ) ).length === photo.length );
  await bob.sync.dropFiles();
  check( "dropped, it needs the server" , ( await refused( bob.sync.getFile( theirs ) ) ) === "offline" );
  bob.net.down = false;
  check( "a file's parts are in no list" , !( await bob.sync.list( "shared" ) ).some( ( row ) => row.id.startsWith( "_file_" ) ) );
  check( "a changed description is caught" , ( await refused( bob.client.getFile( { ...theirs , hash: "AAAA" } ) ) ) === "corrupt" );
  await ann.sync.deleteFile( file );
  await ann.sync.sync();
  check( "a file deleted" , ( await refused( bob.client.getFile( theirs ) ) ) === "missing" );
  const direct = await ann.client.putFile( "shared" , photo.subarray( 5 , 400005 ) );
  check( "a file without the sync" , Buffer.compare( Buffer.from( await bob.client.getFile( direct ) ) , Buffer.from( photo.subarray( 5 , 400005 ) ) ) === 0 );
  await ann.client.deleteFile( direct );

  // The same page again, offline from the start.
  ann.net.down = true;
  await ann.sync.put( "shared" , "kept" , { n: 1 } );
  await ann.sync.close();
  const again = new DocsClient( { api: new DocsApi( { base: base , key: "x" , retries: 0 , fetch: async () => { throw new Error( "down" ); } } ) } );
  again.scope = DocsCrypto.parseToken( token );
  again.holdScope();
  const reopened = new DocsSync( { client: again , store: ann.store } );
  await reopened.start();
  check( "reopened offline" , ( await reopened.list( "shared" ) ).length > 230 && ( await reopened.pending() ).length === 1 );
  await reopened.close();

  // A restored backup: the server's numbers are another run's. What is
  // waiting stays, and what the server no longer has goes.
  const cat = await device( { store: ann.store } );
  check( "what waited went" , ( await cat.sync.pending() ).length === 0 && ( await cat.api.doc( "shared" , "kept" ) ).version > 0 );
  cat.net.down = true;
  await cat.sync.update( "shared" , "kept" , ( now ) => ( { ...now , more: true } ) );
  await cat.sync.sync();
  await cat.store.change( async ( tx ) => {
    const at = await tx.get( "meta" , "at" );
    await tx.put( "meta" , "at" , { ...at , feed: "an older run" , since: 999999 } );
    const ghost = await tx.get( "docs" , "shared\nkept" );
    await tx.put( "docs" , "shared\nghost" , { ...ghost , key: "shared\nghost" , id: "ghost" } );
  } );
  cat.net.down = false;
  await cat.sync.sync();
  check( "after a restore" , ( await value( cat , "ghost" ) ) === null && DocsSync.same( await value( cat , "kept" ) , { n: 1 , more: true } ) && ( await cat.sync.pending() ).length === 0 , await cat.sync.status() );

  // Live: a write there is here without asking. It opens no second stream.
  const live = await device( { live: true } );
  await until( "live" , async () => ( await live.sync.status() ).live );
  let heard = 0;
  live.sync.on( "change" , ( list ) => { heard += list.filter( ( each ) => each.id === "ping" ).length; } );
  await bob.sync.put( "shared" , "ping" , { at: 1 } );
  await until( "heard of it" , async () => ( await value( live , "ping" ) ) !== null );
  check( "told once" , heard === 1 , heard );

  // Two tabs over one database: one syncs, and both write.
  const store = new SyncMemory();
  const [ one , two ] = [ await device( { store: store } ) , await device( { store: store } ) ];
  await Promise.all( Array.from( { length: 20 } , ( _ , n ) => ( n % 2 ? one : two ).sync.update( "shared" , "tabs" , ( now ) => ( { n: ( now ? now.n : 0 ) + 1 } ) ) ) );
  await one.sync.sync();
  await until( "both tabs' writes went" , async () => { await one.sync.sync(); await two.sync.sync(); return ( await one.sync.pending() ).length === 0; } );
  await bob.sync.sync();
  check( "every write counted" , ( await value( bob , "tabs" ) ).n === 20 , await value( bob , "tabs" ) );

  // Deleting everything on the device.
  await two.sync.wipe();
  check( "wiped" , store.stores.docs.size === 0 && store.stores.outbox.size === 0 );

  // Ten people, one counter, all at once: the whole-document helper.
  await Promise.all( [ ann , bob ].flatMap( ( at ) => [ 1 , 2 , 3 , 4 ].map( () => { at.net.down = false; return at.client.updateDoc( "shared" , "stock" , ( now ) => ( { n: ( now ? now.n : 0 ) + 1 } ) ); } ) ) );
  check( "no update lost" , ( await bob.client.readDoc( "shared" , "stock" ) ).value.n === 8 );

  // Rotated under a waiting edit: the owner's is sealed again with the new
  // keys; the old access token is cut off, and says so.
  const owner = await device( { owner: true } );
  const second = new DocsClient( { api: owner.api } );
  second.key = owner.client.key;
  check( "the owner sees it" , ( await owner.sync.get( "shared" , "tabs" ) ).value.n === 20 );
  owner.net.down = true;
  await owner.sync.put( "shared" , "waiting" , { n: 1 } );
  await owner.sync.update( "shared" , "v" , ( now ) => ( { ...now , owner: true } ) );
  await owner.sync.sync();
  owner.net.down = false;
  const rotated = await second.rotateKeys( "shared" );
  check( "rotated" , rotated.docs > 230 && rotated.dropped === 0 , rotated );
  await owner.sync.sync();
  check( "sealed again and sent" , ( await owner.sync.pending() ).length === 0 && ( await second.readDoc( "shared" , "waiting" ) ).value.n === 1 && ( await second.readDoc( "shared" , "v" ) ).value.owner === true , await owner.sync.pending() );
  await bob.sync.sync();
  check( "a revoked key is signed out" , ( await bob.sync.status() ).state === "signed_out" , await bob.sync.status() );
  check( "what it has still reads" , ( await value( bob , "tabs" ) ).n === 20 );

  for ( const at of [ bob , cat , live , one , owner ] ) await at.sync.close();
  if ( failed ) process.exit( 1 );
  console.log( "ok: offline, lost, met, filed, restored and rotated" );
  process.exit( 0 );
} ).catch( ( error ) => {
  console.error( error );
  process.exit( 1 );
} );
