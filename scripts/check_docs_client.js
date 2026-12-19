#!/usr/bin/env node
// Runs static/js/docs_client.js the way another app does: with docs_crypto.js
// and the vendored libsodium, a server behind an api object, and nothing of
// this app's page (no Dom, I18n, Api, DocsTree, document or indexedDB). It
// opens with an access token, finds folder keys, seals, reads back, keeps to
// what it was told it may do, and recovers when the keys were rotated.
//
// Run by the tests, or on its own: node scripts/check_docs_client.js
const fs = require( "fs" );
const path = require( "path" );
const vm = require( "vm" );

const root = path.join( __dirname , ".." );
const module_object = { instantiateWasm() { module_object.onAbort( "no WebAssembly" ); return {}; } };
const page = { libsodium_mod: module_object , crypto: require( "crypto" ).webcrypto , TextDecoder , console };
page.self = page;
vm.createContext( page );
const Bytes = vm.runInContext( "Uint8Array" , page );
page.TextEncoder = class { encode( text ) { return new Bytes( Buffer.from( text , "utf8" ) ); } };
const load = ( file , name ) => vm.runInContext( fs.readFileSync( path.join( root , "static" , file ) , "utf8" ) + ( name ? "\nglobalThis." + name + " = " + name + ";" : "" ) , page );
load( "vendor/sodium.js" );
load( "js/docs_crypto.js" , "DocsCrypto" );
load( "js/docs_client.js" , "DocsClient" );

let failed = 0;
function check( name , ok ) {
  if ( ok ) return;
  failed += 1;
  console.error( "FAIL " + name );
}

async function refused( promise ) {
  try {
    await promise;
    return "";
  } catch ( error ) {
    return error.code || error.message || "error";
  }
}

// A server in memory: folders, and documents by "collection/id".
function server() {
  const folders = new Map();
  const docs = new Map();
  return {
    folders: folders,
    docs_held: docs,
    async allCollections( offset , limit ) {
      const all = Array.from( folders.values() );
      const next = offset + limit < all.length ? offset + limit : null;
      return { collections: all.slice( offset , offset + limit ).map( ( entry ) => ( { ...entry } ) ) , next: next , max_batch: 100 };
    },
    async createCollection( change ) { folders.set( change.id , { parent: "" , position: 0 , ...change } ); return change; },
    async updateCollection( id , change ) { Object.assign( folders.get( id ) , change ); return { ...folders.get( id ) }; },
    async docs( collection ) {
      const rows = Array.from( docs.values() ).filter( ( row ) => row.collection === collection );
      return { docs: rows.map( ( row ) => ( { ...row } ) ) , next: null };
    },
    async setDoc( collection , id , body , version ) {
      const row = { collection: collection , id: id , version: ( version || 0 ) + 1 , body: body };
      docs.set( collection + "/" + id , row );
      return row;
    },
    async deleteDoc( collection , id ) { docs.delete( collection + "/" + id ); return {}; },
    async rotateCollection( id , locks ) {
      for ( const [ at , lock ] of Object.entries( locks ) ) folders.get( at ).next_lock = lock;
      return { revoked: [] };
    },
    async commitRotation( id ) {
      const done = [];
      for ( const folder of folders.values() ) {
        if ( !folder.next_lock ) continue;
        folder.lock = folder.next_lock;
        delete folder.next_lock;
        done.push( folder.id );
      }
      return { collections: done };
    },
  };
}

page.sodium.ready.then( async () => {
  const C = page.DocsCrypto;
  C.sodium = page.sodium;
  const api = server();

  // The owner, with the master key: a tree of two folders and a share.
  const owner = new page.DocsClient( { api: api } );
  owner.key = C.parseKey( C.generateKey() );
  await owner.keyFor( "root" , true );
  const made = await owner.newLock( "visits" , "root" );
  await api.createCollection( { id: "visits" , name: "visits" , parent: "root" , lock: made.lock } );
  await owner.folders.refresh();
  const shared = await owner.prepareShare( "root" );
  const token = C.makeToken( "api-key" , shared );
  const read_token = C.makeToken( "api-key" , C.readOnly( shared ) );
  check( "the limits come with the folders" , owner.folders.page.max_batch === 100 );

  // Someone with the access token, on a device that knows nothing yet.
  const open = ( text , ask ) => {
    const client = new page.DocsClient( { api: api , ask: ask } );
    client.scope = C.parseToken( text );
    client.holdScope();
    return client;
  };
  const writer = open( token );
  const sealed = await writer.sealBody( "visits" , "v1" , '{"n":1}' );
  await api.setDoc( "visits" , "v1" , sealed , 0 );
  check( "another device reads it" , ( await open( read_token ).openBody( "visits" , "v1" , sealed ) ) === '{"n":1}' );
  check( "the owner reads it" , ( await owner.openBody( "visits" , "v1" , sealed ) ) === '{"n":1}' );
  check( "each sealing is its own" , ( await writer.sealBody( "visits" , "v1" , '{"n":1}' ) ) !== sealed );
  check( "it opens only where it was written" , ( await refused( writer.openBody( "visits" , "v2" , sealed ) ) ) === "corrupt" );
  check( "a read token cannot write" , open( read_token ).canWrite() === false && writer.canWrite() === true );
  check( "a read token cannot seal" , ( await refused( open( read_token ).sealBody( "visits" , "v1" , "{}" ) ) ) === "read_only" );
  check( "no folder, no keys" , ( await refused( writer.sealBody( "elsewhere" , "x" , "{}" ) ) ) === "no_folder" );
  check( "errors need no I18n" , C.fail( "corrupt" ).message === "corrupt" );

  // Nobody to ask is a no; someone to ask is told what about.
  api.folders.set( "loose" , { id: "loose" , name: "Loose" , parent: "root" , lock: "" } );
  await owner.folders.refresh();
  check( "unasked is refused" , ( await refused( owner.sealBody( "loose" , "x" , "{}" ) ) ) === "cancelled" );
  let asked = null;
  owner.ask = async ( question , names ) => { asked = question + " " + names.name + " " + names.parent; return true; };
  check( "asked and agreed" , ( await refused( owner.sealBody( "loose" , "x" , "{}" ) ) ) === "" && asked === "keys_under_parent Loose root" );

  // Rotated meanwhile: the owner still reads everything, a write by a page
  // holding the old keys is sealed again, and the old token is cut off.
  const before = new page.DocsClient( { api: api } );
  before.key = owner.key;
  await before.sealBody( "visits" , "v1" , "{}" );
  const done = await owner.rotateKeys( "root" );
  check( "every folder rotated" , done.folders === 3 && done.docs === 1 && done.dropped === 0 );
  const again = api.docs_held.get( "visits/v1" ).body;
  check( "sealed again" , again !== sealed && ( await owner.openBody( "visits" , "v1" , again ) ) === '{"n":1}' );
  let tries = 0;
  await before.sealAndSend( "visits" , "v2" , "{}" , async ( body ) => {
    tries += 1;
    if ( tries === 1 ) throw Object.assign( new Error( "stale_key" ) , { status: 409 , payload: { error: "stale_key" } } );
    check( "with the new keys" , C.envelopeKeyId( body ) === C.envelopeKeyId( again ) );
  } );
  check( "sent twice" , tries === 2 );
  check( "the old token is cut off" , ( await refused( open( token ).openBody( "visits" , "v1" , again ) ) ) !== "" );

  // A loop of parents from a dishonest server ends.
  api.folders.set( "a" , { id: "a" , name: "a" , parent: "b" , lock: "" } );
  api.folders.set( "b" , { id: "b" , name: "b" , parent: "a" , lock: "" } );
  await owner.folders.refresh();
  check( "a loop ends" , owner.folders.subtree( "a" ).join() === "a,b" );

  if ( failed ) process.exit( 1 );
  console.log( "ok: the browser client works without this app's page" );
} ).catch( ( error ) => {
  console.error( error );
  process.exit( 1 );
} );
