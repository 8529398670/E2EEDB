# E2EEDB

A self-hosted, end-to-end encrypted document store that works like a minimal
Firestore: collections of JSON documents, versioned writes, and a change feed
for sync. The server never sees what is inside a document. Clients encrypt
with libsodium-compatible crypto under a key the server never holds, and the
server stores ciphertext plus the small amount of metadata it needs to find and
sync documents.

- **Services** use an API key and the JSON API, usually through the Go client
  in [`client/`](client/).
- **People** use the Documents screen in the browser. Documents are decrypted
  there with the same key, or with a passphrase that unlocks it.

Sharing documents between accounts, merging concurrent edits, and server-side
search are not in this version.

The web app around it (sign-in links, API keys, two-factor, logs, settings,
backups, Docker) comes from the go-webserver template; `config/api.md` lists
every route.

## What the server sees

| The server knows | The server never sees |
|---|---|
| which account a document belongs to | the document's contents |
| collection ids, and the folder tree: each collection's name, parent and order (plaintext, like Firestore) | the master key, or anything derived from it |
| document ids (chosen by the client; random by default) | the passphrase |
| size of each ciphertext, version, change number, when it changed | |
| a 16-byte key id per document (which key sealed it, not the key) | any collection's keys |
| the account's keyring: the master key sealed under the passphrase | |
| each collection's lockbox: its keys, sealed under its parent's keys or the master key (two, while its keys are being rotated) | |
| which API keys are scoped to which collection, read or write | |

Put nothing secret in collection names or document ids. `client.NewID()` gives
random ids.

## Collections and folders

Collections nest, like folders. Each one has an **id** and a **name**:

- The **id** is what documents are filed under (`/api/collections/{id}/docs/...`)
  and what each document's encryption is bound to. It never changes.
- The **name**, its **parent** and its place among its siblings can change at any
  time. Renaming, moving or reordering a collection touches none of its
  documents, so it needs no key, and a service that writes by id keeps working.
  Names are unique among siblings, ignoring case, and may not hold
  characters that do not show (zero-width ones, or the marks that turn
  text right to left), so nobody can make a folder that looks like another.

Writing a document into an id that has no collection yet makes one at the top
level, named after the id, so code that never thinks about folders keeps
working.

Moving a *document* to another collection does need the key: its ciphertext is
bound to where it is, so the client opens it and seals it again for the new
place, and the server swaps the two in one step
(`POST .../docs/{id}/move`, or `client.MoveDoc`). Deleting a collection deletes
every collection under it and every document in them, each leaving a tombstone
in the change feed. One call deletes at most `docs.max_delete_docs` documents
(default 50,000); past that it is `413 delete_too_large`, and a call with
`partial: true` deletes a page of the documents and answers `done: false`
until the last call takes the folders too. The Go client and the browser do
that for you. `docs.max_collections` and `docs.max_depth` cap how many
there are and how deep they nest.

In the browser, the Documents screen shows the tree: drag a collection to
reorder or nest it, drop documents on one to move them (press and hold first on
a touch screen), or use each one's menu for New, Rename, Move to and Delete.
Every change can be undone.

Known limits, by design:

- **Rollback and withholding.** A malicious server cannot read or forge a
  document, or move one to another collection or id: the ciphertext is bound
  to its place. It can still serve an older version it kept, or pretend a
  document does not exist. Version numbers are not authenticated.
- **A key rotation can be rolled back for a client with no memory.** Once a
  client has seen a rotation (see "Rotating keys"), it refuses the lockbox
  from before it. A client that never saw it cannot tell: a new device, a
  browser whose site data was cleared or that used **Forget this device**, or
  a Go client without `client.WithState`, which remembers only while the
  process runs. A dishonest server can hand such a client the old lockbox,
  whose keys a revoked access token still holds.
- **A rotation signs again what it finds.** The reseal pass opens every
  document under the old keys and seals it under the new ones, so a document
  the server planted with a revoked holder's old write key before the
  reseal comes out signed with the new keys. Revoked access keys are cut off
  the moment the rotation starts, so this takes a dishonest server working
  with the holder, and it can date such a document to before the rotation.
  A sharee's real writes look the same, so the client cannot tell them apart.
- **The keyring can be guessed against.** Anyone holding the database can try
  passphrases offline. Argon2id makes each guess expensive, but a weak
  passphrase is still weak. Use a long one, or never set one: services use the
  raw key and do not need a keyring.
- **One node.** Each instance's `docs.db` is SQLite in WAL mode, written by one server process.
- **Sharing with write access lets someone add folders.** Whoever holds a
  read/write access key can make folders inside the shared one. They always
  get random ids, and the Go client refuses to write your own documents into
  them unless asked to. It knows them by the owner tag in each lockbox,
  which only your master key makes, not by anything the server says. The
  Documents screen marks them in the folder list once your key is unlocked.
  What a key adds is
  capped (`docs.share_quota_mb`, `docs.share_max_collections`), so it cannot
  use up your quota or folder limit. You can still add to a shared folder
  past that cap.
- **An access key sees that you are busy elsewhere.** Change numbers count
  every change in the account, so the gaps in what an access key syncs show
  how much changed outside its folder, though not where or what. Each account
  has its own counter, so nobody sees another account's activity.
- **The web page trusts the server it came from.** The browser runs the
  JavaScript the server sends, so a dishonest server could send a page that
  takes the master key (or an access token) as you type it. Behind a proxy
  such as Cloudflare, the proxy can change the page too, so it is trusted
  the same way (see "Deploying behind Cloudflare"). Only the Go client, built
  from source you hold, is safe from that.
- **An admin can sign in as you.** Admins hand out sign-in links, so an
  admin can reset your two-factor and make a link for your account (the
  owner can do it to an admin). That session sees what you see without a
  key: the folder tree and names, and the keyring, so it can try
  passphrases offline. The account's log then shows "signed in with a link
  issued by" that admin, and each keyring read. It cannot open a document without the master key or
  passphrase. Give admin rights only to people you would trust with that,
  and use a long passphrase or none.
- **An opened access token stays in the tab.** Opening Documents with an access
  token keeps it in that tab's `sessionStorage`, so a reload stays open, until
  the tab is closed. Close the tab on a shared computer.

## Keys

Every account has one **master key**: 32 random bytes, written in standard
base64. Make one with the browser's **Generate a new key** button or with
`client.GenerateKey()`, and keep a copy. Losing it, with no passphrase set,
loses the documents. Nobody can recover them, the server included.

A **passphrase** is optional. Setting one stores the master key, sealed under
an Argon2id hash of the passphrase, as the account's keyring on the server.
The browser fetches the keyring and opens it. Changing the passphrase replaces
the keyring and never re-encrypts documents. Only a signed-in browser reaches
the keyring (`/api/keyring`). An API key gets 403, even the account's own full
key, so a script that was never given the master key cannot take the keyring
away to guess the passphrase, or replace it. Services hold the raw key.

No key gets there the long way round either. A key makes no login link for
an account that already exists: not its own (the template's `may_sign_in`
switch is left out here) and not anyone else's (`reissue-login` is
browser-only). An admin key may still make a new account, with its link, but
a browser whose way in started with a key's link, and every browser that one
signs in through links of its own, gets `403 key_made_session` from the
keyring: it unlocks with the master key only. Every keyring read is on the
account's log, saying who issued the link when that was someone else.

### Collection keys and access keys

Every collection also has **its own keys**: a read key that encrypts its
documents, and a write key that signs them. They live in the collection's
**lockbox**, sealed under its parent's keys (the master key's, at the top
level), so:

- the master key opens every collection;
- a collection's keys open that collection **and every collection under it**,
  and nothing beside or above it;
- a **read-only** key holds only the read half. It opens documents but cannot
  sign one, and readers refuse unsigned documents, so it cannot forge a
  document even with the server's help. Nor can it plant keys for a folder
  under its own: every lockbox is signed by its parent's write key, which a
  read-only key does not hold. The server also refuses its
  writes.

To hand one collection to someone, use **Share...** in that collection's menu
on the Documents screen (unlocked with the master key). Choose read only or read
and write, name it, and set when it expires. It shows an **access key**
(`e2eedb-ck.…`) once. The access key holds:

- a **scoped API key** that the server lets reach only that collection's subtree,
  only on the document routes (`/api/collections…`, `/api/changes`), read or
  write. Everything else, including `/api/me`, the keyring and other keys, is
  403. It appears in your API keys list, where you revoke it;
- the collection's keys. These never leave the client: only the API key part
  is sent.

Whoever gets it pastes it under **Have an access key?** on the signed-out page
(no account needed), or, in Go, uses `client.NewScoped( baseURL , token )`. A
scoped key cannot move, delete or leave its own collection, give it a
lockbox, or make one at the top level. No access key is made for a
collection with no lockbox yet (`409 lock_required`): sharing gives it keys
first. It can make, move and delete collections inside its own. The
server picks the id of each one it makes, so it cannot take an id your own
code writes to by name, and the client sends the new collection's lockbox in
a second call, once it knows the id. The one id it may send itself is that of
a collection deleted from inside its own, to undo the delete
(`400 id_not_reusable` otherwise); the server remembers those for as long as
it keeps tombstones (or until the account holds more than
`docs.max_tombstones` of them, the oldest going first). A collection made that way has no
owner tag in its lockbox (see "Lockboxes"), and the Go client will not write
your documents into one, or into anything under one, unless you pass
`client.AllowShared()` (`ErrSharedCollection` otherwise). The Documents
screen asks first. The server also reports it (`by_key`), but neither client
goes by that: a dishonest server could leave it out.

Where a collection sits is only the server's word, so a client never quietly
gives keys to a folder that has none yet and that the server puts under a
parent: they would be wrapped for the parent's keys, which open for whoever
holds an access key to the parent. The Go client refuses
(`ErrSharedCollection`) unless you pass `AllowShared`, and the Documents
screen asks, naming the parent. A folder at the top level gets its keys
without asking, since only the master key opens those.

Sharing first gives every collection in the subtree its keys, and seals any
private envelope in it (which only the master key opens) again as a
collection envelope. A collection in the subtree whose keys are not your own,
or that has none yet, could be there only because the server says so: if it
holds private envelopes, sharing stops before it changes anything and names
it. Move it out, or its documents, then share again. In Go, `PrepareShare` does that and returns the keys, and
`client.NewAccessToken( scopedAPIKey , keys )` builds the token. API keys
are minted from a signed-in browser only, as for every key.

**Revoking** the API key cuts access at once. Deleting the collection revokes
every access key for it, and a key never reaches a later collection that
reuses the id. Revoking does not change the collection's keys, though: the
server stops serving them, but someone who kept the token still holds keys
that open whatever the collection holds later and sign documents its readers
accept, if they get the ciphertext some other way (a leak, a backup, a
dishonest server). Moving a collection out of a shared subtree is the same:
the server stops serving it to that token, but its keys stay.

**Rotate keys...** in a collection's menu closes that. It gives the collection,
and every collection under it, new keys, and seals every document in them
again under those (see "Rotating keys" below). From then on the old keys open
nothing new, and nothing signed with them is accepted. It revokes every
access key for a collection in that subtree, since what their tokens carry is
the old keys: share again afterwards. Access keys for a collection above it
keep working. What someone could read before, they could have copied, so
documents nobody changes since are not made secret again: they are sealed
again so that forgeries under the old write key are refused. In Go,
`store.RotateKeys( ctx , "projects" )`.

### Moving an account

Moving an account to another instance or server (the Directory's **Move to
another instance…** in ProjectPortal, or an account export and import) takes
its keyring, folders and documents along byte for byte. Nothing in them names
the account or the server, so the person unlocks them on the new side with the
same passphrase. Three rules hold:

- They go only into an account with no keyring, folders or documents of its
  own (`409 conflict` otherwise): another keyring could not open them.
- Folder and document ids are kept, since the encryption is bound to them.
- Access keys given out for shared folders stay behind: they are credentials
  of the old account and stop working when it is deleted. Share those folders
  again from the new account. The move's `not_transferred` list says so
  (`document_shares`).

The receiving server's document limits apply; documents that do not fit are
refused, not cut short. A copy between two accounts in one instance still
leaves documents behind, since a copy would be unreadable under the other
account's keyring.

## Go client

```go
import client "github.com/8529398670/E2EEDB/client"

key , _ := client.GenerateKey()        // once; keep it with your secrets
store , err := client.New( "https://docs.example.com" , apiKey , key ,
	client.WithState( "/var/lib/myapp/e2eedb-state.json" ) )  // remembers key rotations seen

meta , err := store.Set( ctx , "invoices" , client.NewID() , invoice , client.MustNotExist() )
_ , err = store.Get( ctx , "invoices" , meta.ID , &invoice )
_ , err = store.Set( ctx , "invoices" , meta.ID , invoice , client.IfVersion( meta.Version ) )
err = store.Each( ctx , "invoices" , func( meta client.Meta , data json.RawMessage ) error { ... } )

folder , err := store.CreateCollection( ctx , client.NewCollection{ Name: "Archive" } )
_ , err = store.MoveDoc( ctx , "invoices" , meta.ID , folder.ID )   // re-sealed for its new place
_ , err = store.MoveCollection( ctx , "invoices" , folder.ID , "" ) // nest invoices inside Archive
_ , err = store.Delete( ctx , "invoices" , meta.ID )

changes , err := store.Changes( ctx , since , 500 )  // sync: keep changes.NextSince and changes.Feed
page , err := store.ChangedDocs( ctx , since , 500 )  // the same, with every document decrypted

op , err := store.SetOp( ctx , "invoices" , client.NewID() , invoice , client.MustNotExist() )  // sealed once; keep it until it is answered
results , err := store.Batch( ctx , []client.Op{ op , client.DeleteOp( "invoices" , old.ID , client.IfVersion( old.Version ) ) } ,
	client.AllOrNothing() , client.IfFeed( page.Feed ) )

_ , err = client.Update( ctx , store , "stock" , "shirts" , func( item *Item , found bool ) error { item.Count-- ; return nil } )  // again if someone got there first
found , err := store.GetMany( ctx , []client.Ref{ { Collection: "invoices" , ID: "a" } } )  // any number, in order
access , err := store.Access( ctx )     // what this key reaches, when it expires, what is left
err = store.Listen( ctx , func( heard client.Heard ) { ... } )  // runs until ctx ends; see "Live updates"

file , err := store.PutFile( ctx , "invoices" , "scan.pdf" , "application/pdf" , reader )  // keep file in a document
err = store.GetFile( ctx , file , writer )

rotation , err := store.RotateKeys( ctx , "projects" )  // after revoking someone's access key
```

Errors: `ErrNotFound`, `*ConflictError` (`ErrConflict`, with the current
version), `ErrWrongKey`, `ErrCorrupt`, `ErrTooLarge`, `ErrQuota`,
`ErrSyncExpired` (start again from 0), `ErrBatchRefused` and `ErrNotApplied`
(an all-or-nothing batch that was not applied, and an op in it that was fine),
`ErrFeedChanged` (see "Sync"), `ErrRotating` (the collection's keys
are being rotated: finish that first), `ErrSharedCollection` (the keys are not
this master key's own, or would not be: pass `AllowShared` to write anyway),
`ErrRolledBack` (the server sent keys from before a rotation this client has
seen), and `*APIError` for anything else. A
client that cached a collection's keys before they were rotated fetches the
new ones by itself (`Set` and `MoveDoc` retry once on `ErrStaleKey`).

A request is sent again up to three times, waiting longer each time (or as long
as `Retry-After` says, up to a minute), after `429` and `503`, which mean
nothing was done. After a lost connection, `502` or `504`, only what is safe
twice is: reads, and writes and deletes with `IfVersion`. `WithRetries( 0 )`
turns it off, and the context ends the waiting.

The package depends only on the standard library and `golang.org/x/crypto`.

### Sync

`GET /api/changes?since=N` lists every write and delete in the account after
change number N, oldest first. Start from 0. Keep calling with `next_since`
while `more` is true, and store `next_since` and `feed` for next time.

`include_body=true` adds each live document's envelope as `body`, so one
request brings many documents. A page then ends at `limit` changes or 8 MiB of
ciphertext, whichever comes first (one document always fits), with `more`
true when something is left.

`feed` is a random id for this run of change numbers. It stays the same until
the numbers start over: after a backup is restored, or when the account was
moved or imported here. When it is not the one you stored, start again from 0.
Keep writes you have not sent yet: send them once you have caught up.

A deleted document shows up once with `deleted: true` and is purged after
`docs.tombstone_days`, or sooner once the account holds more than
`docs.max_tombstones` of them (default 100,000; the oldest go first). A client
that last synced before a purged one gets `410 sync_expired` and starts again
from 0. So does one whose `since` is past the account's newest change. Until it is purged, a tombstone counts 128 bytes against the quota, and
so does each deleted folder the server remembers for undo, so writing and
deleting over and over cannot grow an account without limit. For the same
reason a new folder needs 128 bytes of room left.

An access key sees the changes in its own collection and those under it.
Three things to know:

- A collection moved into or out of that subtree is not reported: its
  documents' change numbers stay as they were. Compare `GET /api/collections`
  with what you have.
- `feed` is the account's, so every access key for one account sees the same
  one.
- Copying an old `docs.db` into place by hand keeps its feed id. Restore
  through a backup instead, which gives every account a new one.

Change numbers are counted per account.

### Live updates

`GET /api/docs/stream` is a stream of server-sent events that says when there is
something to fetch, so nobody has to ask again and again:

```
event: docs
data: {"feed":"<feed>","seq":42}

event: folders
data: 1
```

`docs` comes first when the stream opens, then after every write, with the
newest change number the key can see. Call `GET /api/changes` when `feed` or
`seq` is not what you have. `folders` means a collection was made, renamed,
moved, deleted or given other keys. No document or id is ever in it, and an
access key hears only about its own collection and those under it: a write
elsewhere in the account sends it nothing.

The stream ends when the key is revoked or expires. One key may have 64 open,
and one account 256. `EventSource` cannot send an `Authorization` header, so
with an API key read it with `fetch`: `DocsApi` in the browser and `Listen` in
Go do, and connect again by themselves. A proxy in between must not buffer it.

### Reading many, and what a key may do

`POST /api/docs/get` `{ "docs": [ { "collection" , "id" } ] }` reads up to 100
documents from one moment. The answer has one entry for each, in order, with
`doc` left out where there is none. It ends early at 8 MiB (`more: true`): ask
again for the rest.

`GET /api/docs/access` says which `collection` the key is for (`""` for the
whole account), whether it may `write`, when it `expires_at`, `used_bytes` and
`quota_bytes`, the size limits, and its rate limit.

### Files

An attachment is cut into parts of 360,000 bytes. Each part is an ordinary
document in the collection, sealed and signed like any other, with the raw
bytes in place of JSON and the id `_file_<file id>_<part number>`. So quotas,
access keys, backups and key rotation cover files with nothing more to do. The
change feed names parts but never carries their bodies, even with
`include_body=true`: a client downloads a file when it is opened, not every file
with every sync.

What describes the file goes in a document, so only someone with the keys sees
its name, type and exact size:

```json
{ "file": "<id>" , "collection": "notes" , "size": 812345 , "part": 360000 ,
  "hash": "<BLAKE2b-256 of the whole file, base64>" , "name": "cat.jpg" , "type": "image/jpeg" }
```

Both clients write and read it (`putFile`, `getFile`, `deleteFile`). They check
every part and then the hash of the whole, so a missing, swapped or shortened
part is an error and never a damaged file. Things to know:

- A file never changes. To replace one, store a new one and delete the old.
- Deleting the document does not delete its file: call `deleteFile` as well.
- The parts stay in the collection they were stored in. Moving the document to
  another collection does not move them, and the description still finds them.
- The server sees how many parts a file has and how big they are.
- Files count against the quota like any document. Base64 makes them a third
  larger on the way, not once stored.

### Conditional writes

`if_version` on a write or delete: absent means unconditional, `0` means only
if there is no live document, and `n` means only if the live document is at
version `n`. A mismatch is `409 version_conflict` with `current_version`.
A version goes up by one on every write and delete. A new document's first
version is its change number, not 1, so a document made again after its
tombstone was purged starts above every version the old one had, and a stale
client's `if_version` cannot match it.

### Sending a write again

When the answer to a write is lost, send the same request again. With
`if_version`, the server can tell it from a new one and answers `200` with
`repeated: true` and the document's version, writing nothing:

- **A write** counts as sent again when the live document is byte for byte the
  `body` sent. Every sealing has its own random nonce, so keep the sealed body
  and send that one; sealing again makes a different write.
- **A delete** with `if_version: n` counts as sent again when the document was
  deleted at exactly version `n` and not changed since. After its tombstone is
  purged it is a 404. A document that was moved away was not deleted, so that
  is a 404 too.

Once anyone has replaced the document, it is `409 version_conflict` as ever.
A request without `if_version` is always carried out again. If the collection's keys were rotated in between, the document was sealed
again: the old body gets `409 stale_key` or `version_conflict`, so open the
new one, merge, and seal again.

### Many writes at once

`POST /api/docs/batch` runs up to 100 writes and deletes, in order, in one
transaction:

```json
{ "atomic": false , "if_feed": "<feed>" , "ops": [
  { "op": "set" , "collection": "notes" , "id": "a" , "body": "<envelope>" , "if_version": 3 } ,
  { "op": "delete" , "collection": "notes" , "id": "b" , "if_version": 7 }
] }
```

The answer has one entry in `results` for each op, in order, with the `status`
its own route would have given: `200` with `doc` (and `repeated`), or an
`error` with the same fields beside it (`current_version` and `live` on a
conflict, `max_bytes`, `quota_bytes`). Each op stands alone, so look at every
status: the request is `200` even if some were refused.

- **`atomic: true`** is all or nothing. If any op is refused, the request is
  `409 batch_refused`, nothing is written, and `results` names every problem;
  ops that were fine say `424 not_applied`.
- **`if_feed`** refuses the batch (`409 feed_changed`) when the account's feed
  is another one now. After a restore, versions go back too, so an old
  `if_version` could match by accident. Send it with anything queued offline.
- **Sizes:** each document may be up to `docs.max_doc_kb`, and the whole request
  up to `server.body_limit_bytes`, as sent. With the defaults that is about 750
  KB of envelopes in one batch, so split by size as well as count.
  `GET /api/collections` gives the limits as `max_doc_bytes`, `max_body_bytes`
  and `max_batch`.
- The same document twice, an unknown field, or more than 100 ops refuses the
  whole request with `400`.

An access key's batch is held to its own collection and those under it: any
other op is a `404`, and a read-only key is refused whole.

### Rate limits

Requests are counted per address (`server.rate_limit_max`, 120 a minute) until
their API key has proved good. From its second request on, a key has its own
budget (`server.rate_limit_key_max`, 600 a minute) wherever it is used from, so
an app that relays for many people through one key is not held to one
address's. Requests whose key does not resolve stay on the address's budget.
A `429` says the budget is used up for the window.

## From the shell: get, set, rm

The binary reads and writes one document at a time through the Go client, so
a script gets the same encryption without writing Go. Plain curl cannot: the
server only takes and gives back envelopes.

```bash
e2eedb set notes/todo "buy milk"          # text from an argument
echo "line two" | e2eedb set notes/todo   # or from stdin, byte for byte
e2eedb get notes/todo                     # prints the text as it was stored
e2eedb set -json notes/cfg '{"a":1}'      # JSON stored as it is
e2eedb rm notes/todo
```

The address is `COLLECTION/ID`. Text is stored as a JSON string. `get`
prints a string document exactly, and any other document as indented JSON.
`-if-version N` on `set` and `rm` makes the write conditional (`0`: only if
there is no document yet). A failed command exits 1 and says why on stderr.

They read `~/.config/e2eedb/client.yaml`, or the file named by `-config`.
It holds the master key, so it must be mode 0600 or the command refuses it:

```yaml
url: https://docs.example.com
api_key: <an API key from the Account screen>
master_key: <the account's master key>
# or, for one shared collection, in place of api_key and master_key:
# access_token: e2eedb-ck....
```

The key rotations the client has seen are kept in `client-state.json` beside
it (`state:` names another file).

## Crypto format

One format, built from these pieces:

- **Collection envelope**: what every document write produces. It is sealed
  with its collection's read key and signed with its write key.
- **Private envelope**: the other option. It is sealed with the master key
  alone, so no access token can open it, and it is never shared as it is.
  Clients don't write one unless asked (`Key.Seal`, `DocsCrypto.seal`). They
  open one with the master key, and sharing seals it again as a collection
  envelope.
- **Lockbox**: a collection's keys, wrapped and signed by its holder.
- **Keyring**: the master key, wrapped under a passphrase.

The Go client (`client/crypto.go`, `client/crypto_collection.go`) and the
browser (`static/js/docs_crypto.js`) both implement them.
`client/testdata/vectors.json` pins them, and `scripts/check_crypto.js` (run by
`go test ./server/static`) holds the browser to the same vectors. The first
byte of an envelope names its kind: `0x01` private, `0x02` collection.

### The master key

Subkeys from the master key `M` (keyed BLAKE2b, `crypto_generichash`):

```
enc_key = BLAKE2b-256( key = M , message = "e2eedb/master/enc" )
key_id  = BLAKE2b-128( key = M , message = "e2eedb/master/kid" )
```

`key_id` names the master key wherever it appears: in the keyring, in the `by`
of a top-level lockbox, and in a private envelope.

The keyring (`GET/POST /api/keyring`, stored as opaque text):

```json
{"alg":"argon2id13","ops":2,"mem":33554432,
 "salt":"<16 bytes>","nonce":"<24 bytes>","key_id":"<16 bytes>","wrapped":"<48 bytes>"}
```

```
wrap_key = crypto_pwhash( 32 , passphrase (UTF-8, as typed) , salt , ops , mem , ALG_ARGON2ID13 )
wrapped  = XChaCha20-Poly1305-IETF( wrap_key , nonce , M , AD = "e2eedb/keyring" || key_id )
```

### Collection keys

Per collection `c`, the client that first gives it keys picks two random
32-byte secrets: a read key `rk` and an Ed25519 seed `ws` (write key), whose
public key is `vk`.

```
enc_key = BLAKE2b-256( key = rk , message = "e2eedb/collection/enc" )
key_id  = BLAKE2b-128( key = rk , message = "e2eedb/collection/kid" )
```

### Envelopes

A document body (the `body` field, standard base64 with padding) is one of:

```
collection = 0x02 || key_id (16) || nonce (24) || XChaCha20-Poly1305-IETF( enc_key , nonce , plaintext , AD ) || sig (64)
             AD  = 0x02 || key_id || collection || 0x00 || doc_id
             sig = Ed25519-sign( ws , envelope-before-sig || collection || 0x00 || doc_id )

private    = 0x01 || key_id (16) || nonce (24) || XChaCha20-Poly1305-IETF( enc_key , nonce , plaintext , AD )
             AD  = 0x01 || key_id || collection || 0x00 || doc_id
```

Use the collection key's `enc_key` and `key_id` for a collection envelope, and
the master key's for a private one. `plaintext` is the document's JSON as
UTF-8. The nonce is random. The AD binds the ciphertext to its collection and
id. Readers check a collection envelope's `sig` against `vk` before
decrypting. A scoped key may only write collection envelopes.

### Lockboxes

The lockbox (`lock` on the collection, opaque text to the server) is wrapped
and signed by a holder: the master key for a top-level collection, or the
parent collection's keys.

The holder's secret `h` is:

- the master key `M`, for a top-level collection;
- for a parent collection, its `rk` for the read half and its `ws` for the
  write half.

```
wrap_r = BLAKE2b-256( key = h_read  , message = "e2eedb/lock/wrap-r" )
wrap_w = BLAKE2b-256( key = h_write , message = "e2eedb/lock/wrap-w" )
read   = XChaCha20-Poly1305-IETF( wrap_r , nonce_r , rk || vk , AD = "e2eedb/lock/read"  || 0x00 || c || 0x00 || parent )
write  = XChaCha20-Poly1305-IETF( wrap_w , nonce_w , ws      , AD = "e2eedb/lock/write" || 0x00 || c || 0x00 || parent )
```

The holder signs it with its own Ed25519 key. A parent collection uses its
write key `ws`, checked with its `vk`. The master key uses one derived from
it:

```
lock_seed = BLAKE2b-256( key = M , message = "e2eedb/lock/sign-seed" )
sig       = Ed25519-sign( holder , "e2eedb/lock/sign" || 0x00 || c || 0x00 || parent || 0x00 || key_id || epoch || nonce_r || read || nonce_w || write )
```

`epoch` is 8 bytes, big-endian: how new the keys are. Keys made fresh get the
time in Unix seconds, or one more than the highest epoch the client has seen
for that id when that is later. A rotation's new keys get one more than the
keys they replace. A move re-wraps the same keys, so it keeps the epoch. It
is at least 1 and at most 2^53 - 1, so a browser's numbers hold it exactly.

A collection whose keys the master key made also carries the owner tag
`own`, which only the master key can make or check:

```
own = BLAKE2b-256( key = M , message = "e2eedb/lock/own" || 0x00 || c || 0x00 || key_id )
```

```json
{"parent":"<parent id, or \"\">","by":"<holder's key id>","key_id":"<c's key id>","epoch":1793000000,
 "nonce_r":"…","read":"…","nonce_w":"…","write":"…","sig":"…","own":"…"}
```

`sig` does not cover `own`, so a re-wrap for a move carries it over unchanged,
whoever does the move. It names `c` and `key_id`, not the parent, so it stays
true, and copying it onto other keys makes it fail. Clients add it when they
make a collection with the master key in hand. They leave it out when they
give keys to an existing folder that has none, unless that folder is at the
top level: under a parent, such a folder could be anyone's who holds the
parent's keys. A master-key client treats a collection as its own only if
its lockbox, and every lockbox above it, carries a valid `own`. A folder made
inside one that is not its own gets no `own` either. Ownership belongs to
each set of keys: a collection's `next_lock` is judged by its own `own`, not
by `lock`'s.

Every reader checks `sig` before opening `read`, and a lockbox without a valid
one opens for nobody. A read-only key holds the parent's `vk` but not its
`ws`, so it cannot plant a lockbox for a folder under its own.

A holder without a write half (a read-only key) opens only `read`, so
everything under it is read-only too.

The server sets a lockbox only once (`409 lock_exists`). The one exception is
a move: moving a collection to another parent sends its lockbox wrapped again
for that parent, and the server refuses the move without one
(`409 lock_required`), or with one that names another `key_id`
(`409 lock_mismatch`): a move re-wraps the same keys and never swaps them.

### Rotating keys

A rotation gives a collection `R` and every collection under it new keys.
Each one gets a second lockbox, `next_lock`, in the same format as `lock`:

- `R`'s is wrapped for the same holder as its `lock` (its parent's keys, or
  the master key at the top level), which is not rotated;
- every other one's is wrapped for its parent's **new** keys, so the new
  keys form a tree of their own.

The owner tag carries over as it was: a collection the master key's keys
made gets one for its new keys, one made through an access token does not.

It runs in three steps, because the documents are too much for one request:

1. `POST /api/collections/{R}/rotate` with `locks`, the new lockboxes, parents
   first, in as many calls as it takes. The call that carries `R`'s starts
   the rotation and revokes every access key scoped to a collection in the
   subtree. In the same step the server gives each of those collections a
   new internal `born` value, which every access key is tied to (the same
   check that stops a key reaching a later collection that reuses a deleted
   one's id), so those keys stop working at once, even if revoking one fails
   or a key was being made at that moment. The commit revokes any left over
   again.
2. The client seals every collection envelope in the subtree again with the
   new keys, each with `if_version`, through the ordinary write route.
3. `POST /api/collections/{R}/rotate/commit`. Once every collection has a
   `next_lock` and every collection envelope in them names the new keys'
   `key_id`, each `next_lock` becomes its `lock`, all at once. Otherwise it
   is `409 rotate_incomplete`, saying how many are left.

Meanwhile readers open a collection envelope with whichever keys it names,
old or new, and writers seal with the new ones. The server reads the
`key_id` a lockbox names and the 16 bytes after an envelope's first byte,
and takes a collection envelope only if it names the keys its collection
uses now: the new ones mid-rotation, otherwise `lock`'s (`409 stale_key`).
Until the commit, the subtree's collections cannot be made, moved or given
lockboxes, and no access key can be made for them (`409 rotating`).

A rotation stopped half way stays as it is: documents open with either
keys, and starting it again on `R` finishes it (the new keys already staged
are kept). Private envelopes are not touched: only the master key opens them.

**Nothing planted stops it.** Whoever holds a read/write access key to the
subtree, and expects to be cut off, could plant something in it beforehand.
So a collection in the subtree whose `lock` does not open (a bad signature,
or a lockbox copied from another folder) gets new keys as if it had none,
and a collection envelope that no key opens (its signature or ciphertext
does not check out, or it names neither the old keys nor the new) is
deleted, if it has not changed since it was read: no reader accepts one,
and the commit waits for every envelope to name the new keys. Go lists them
in `Rotation.Broken` and `Rotation.Dropped`; the Documents screen says how
many. A lockbox from before a rotation the client has seen (`ErrRolledBack`)
still stops it.

The server checks the shape of every lockbox it is given, as `lock` or
`next_lock`: one JSON object with every field above at its right size, each
name once and spelt exactly so (Go reads `KEY_ID` as `key_id`, a browser does
not), `parent` naming the collection's real parent, and an `epoch` at most
2^32 seconds past the server's clock, so no folder can be given the last
epoch there is and never be rotated (`400 bad_lock` otherwise). Both clients
refuse to open a lockbox with any other name. The server still cannot open
one. Sending a `next_lock` again for a collection already
staged replaces it.

**Calling it off.** `POST /api/collections/{R}/rotate/abort` (or
`client.AbortRotation`) drops every `next_lock` in the subtree, so the
collections keep their keys, as long as no collection envelope there is
sealed with the new keys yet (`409 rotate_resealed` once one is: finish the
rotation instead). Access keys revoked when it started stay revoked. The
client that calls it off forgets the rotation; any other client that saw it
staged cannot tell this from a server rolling the keys back, so it refuses the
old keys until a new rotation of `R` runs.

**Rolling it back.** Each `next_lock` carries an epoch one more than its
`lock` (see "Lockboxes"). Every client remembers the highest epoch it has
seen for each collection, as a `lock` and as a `next_lock`, and refuses a
lockbox below it (`ErrRolledBack` in Go):

- a `lock` below the highest `lock` seen;
- a `lock` below the highest `next_lock` seen, unless a `next_lock` one epoch
  on is still there and opens (the rotation still under way);
- a `next_lock` below either.

So once a client has seen a rotation staged, the server cannot go back to the
old keys alone, and once it has seen the commit, not even dressed up as a
rotation still under way. The client that rotates records both.

The browser keeps this in IndexedDB, per account (or per access token), and
**Forget this device** on the Documents screen drops it. The Go client keeps
it in memory for as long as the `Client` lives, and across restarts with
`client.WithState( path )`: a JSON file, mode 0600, written atomically, that
several accounts and tokens can share. A client with no memory cannot tell
(see "Known limits").

### Access tokens

An access token is `e2eedb-ck.` followed by the unpadded URL-safe base64 of
`{"k":"<api key>","c":"<collection>","r":"<rk>","v":"<vk>","w":"<ws, read/write only>"}`.

### Keyring cost

New keyrings use 2 passes over 32 MiB (about 3.5 seconds in the browser's
plain-JS libsodium). Each keyring records its own cost, so one made with other
settings opens too. Clients refuse keyrings asking for more than 10 passes or outside 8 MiB-1 GiB
of memory, so a server cannot make them spend unbounded time on an unlock.

### In the browser: plain JavaScript, no WebAssembly

The page's Content-Security-Policy stays `script-src 'self'`, with no
`'wasm-unsafe-eval'`. `static/vendor/sodium.js` is libsodium.js 0.8.4 (sumo,
for Argon2id) with its WebAssembly copy cut out by `misc/vendor_sodium.sh`.
The browser runs the plain-JS build libsodium.js ships as its fallback, and
the loader is told never to try WebAssembly. Encrypting and decrypting
documents is instant. A passphrase unlock is slower in plain JS than it would
be in WebAssembly.

### Using the browser client in another app

These files work in any page, without this app's screens. Copy them unchanged
and load them in this order; leave out the last one or two if you do not need
them:

```html
<script src="/js/docs_crypto.js"></script>   <!-- fetches /vendor/sodium.js when first needed -->
<script src="/js/docs_client.js"></script>   <!-- keys, sealing, opening, files -->
<script src="/js/docs_api.js"></script>      <!-- the requests, with retries -->
<script src="/js/docs_sync.js"></script>     <!-- offline copy and syncing -->
```

`DocsCrypto.SODIUM_PATH` says where `vendor/sodium.js` is served.

```js
await DocsCrypto.load();
const token = DocsCrypto.parseToken( accessToken );
const api = new DocsApi( { base: "https://docs.example.com" , key: token.api_key } );
const client = new DocsClient( { api: api } );
client.scope = token;                 // or client.key = DocsCrypto.parseKey( masterKey )
client.holdScope();

await client.writeDoc( "notes" , DocsCrypto.newId() , note , 0 );
await client.updateDoc( "notes" , id , ( note ) => ( { ...note , done: true } ) );   // no one's edit is lost
const { value , version } = await client.readDoc( "notes" , id );
const file = await client.putFile( "notes" , input.files[ 0 ] );
const bytes = await client.getFile( file );
```

The server answers no cross-origin requests, so a page on another site goes
through its own server: give `DocsApi` a path there as `base` (`"/e2eedb"`),
leave `key` out, and let that server add the `Authorization` header. The API key
then never reaches the browser, and the keys that open documents never reach
that server. Any object with the same methods will do in place of `DocsApi`.

Errors carry `code` (`wrong_key`, `corrupt`, `missing`, `rolled_back`,
`rotating`, `read_only`, `no_folder`, `cancelled`, `offline`), or `status` and
`payload` when the server refused. Keys stay in memory; `DocsClient` stores only
which key rotations this device has seen, in IndexedDB.

### An app that works offline

`DocsSync` keeps a copy of the documents on the device, saves every edit there
first, and sends and fetches whenever it can:

```js
const sync = new DocsSync( { client: client , name: "my-app" } );
sync.on( "change" , ( changed ) => redraw( changed ) );      // [ { collection , id } ], from here or elsewhere
sync.on( "status" , ( status ) => showStatus( status ) );    // { state , pending , refused , live , last_sync , error }
sync.on( "conflict" , ( edit ) => showConflict( edit ) );
await sync.start();                                          // ready at once, online or not

const record = await sync.get( "notes" , id );               // { value , pending , ... } or null
await sync.put( "notes" , id , edited , { from: record } );  // saved here; sent when it can be
await sync.update( "notes" , id , ( note ) => ( { ...note , done: true } ) );
await sync.delete( "notes" , id );
const notes = await sync.list( "notes" );
const file = await sync.putFile( "notes" , input.files[ 0 ] );   // works offline too
```

It takes care of batches, lost answers, retries, live updates, several tabs,
restored backups and `sync_expired`.

- **When two edits meet**, they are merged field by field against what the edit
  started from. Where both changed the same field, this device's stays. Pass
  `from`, the record the person was looking at, and a form left open does not
  undo newer changes either. An edit to a document deleted elsewhere is dropped,
  and a delete of one edited elsewhere is too. Whenever something gave way,
  `conflict` gets `{ collection , id , base , mine , theirs , result , clashes }`,
  with the paths of the fields in `clashes`.
- **Your own rules:** pass `merge( edit )` and answer the merged value, or
  `null` for no document. `DocsSync.mergeFields( edit )` is the default, to call
  for the rest.
- **Refused edits** (too large, over quota) wait, and do not hold up the others:
  `pending()` names them with the reason, `discard( collection , id )` gives one
  up.
- **On the device** everything is stored as the server stores it: encrypted,
  with ids, sizes and versions in the clear. `wipe()` deletes it all, and
  `close()` only stops. Use one `name` for each account or access token. The
  browser may clear a site's storage when space is short unless
  `navigator.storage.persist()` was granted, so ask for it.
- **Rotating keys** cuts every access token off: `state` is then `signed_out`,
  and what was still waiting under the old token cannot be sent with a new one.
  Let devices finish syncing first.
- `only( collection )` keeps just some collections, and `store: new
  SyncMemory()` keeps nothing after the page closes.

## Running it

```bash
scripts/run.sh            # build and start; prints the URL
scripts/login.sh          # a sign-in link for the owner
go test ./...             # everything, including the client against the real routes
```

On the Account screen, make an API key for each service. A key acts as its
account: it sees that account's documents and no one else's. That holds even
for an admin's key, since admin rights here only decide who gets in.

Data lives in `~/.config/e2eedb/`. `control.db` holds the owner and the list
of instances; each instance is a folder, `instances/<iid>/`, with its own
`app.db` (bbolt: accounts, sessions, keys), `docs.db` (SQLite: documents) and
`storage/`. One instance's accounts and documents are never in the same file
as another's. A server from before instances kept one `app.db` and one
`docs.db` in `~/.config/e2eedb/`; its first start moves both into an instance
of their own. `manage backup` and the scheduled backup hold every instance's
`app.db` and `docs.db`, and an instance export from the Instances screen holds
that instance's. `docs:` in `config/config.yaml` sets the largest document
(`max_doc_kb`), the per-account quota (`quota_mb`, with 128 bytes for each
tombstone and each deleted folder), how long deletes stay visible to syncing clients
(`tombstone_days`, `max_tombstones`), how many documents one folder delete
takes (`max_delete_docs`), and how much writes through one
access key may grow its shared folder (`share_quota_mb`,
`share_max_collections`; 0 leaves only the account's limits). The share's
bytes count its live documents and tombstones, and what folders deleted from
it still hold until purged. An access key
that reaches either cap, or the account's own, gets `413
share_quota_exceeded` or `413 share_too_many_collections`. The hourly `docs` job purges old
tombstones and the documents of deleted accounts.

### Reaching it from another container

Another app's container on the same machine can talk to this one directly, over
a private Docker network, without the published port. Set its name on the host
and run `docker/run.sh` again:

```yaml
docker:
  network: my-apps
```

The script makes the network if there is none by that name (`--internal`, so it
gives no way out to the internet) and joins the container to it beside the
default one; the published port stays as it is. Put the other container on
`my-apps` too, and it reaches this one at
`http://<docker.container>:<server.port>`. Every container on the network can
reach this server, so put only the apps that need it there.

## Deploying behind Cloudflare

**Use a Tunnel.** With `cloudflared` on the same host, nothing listens on the
internet and every request comes in over the tunnel. In
`config/config.yaml`:

```yaml
server:
  host: 127.0.0.1
  public_url: https://db.example.com
  secure_cookies: true
  trust_proxy: true
  trusted_proxies: [127.0.0.1, "::1"]
  proxy_header: CF-Connecting-IP
```

When the app runs in Docker and `cloudflared` on the host, trust the bridge
gateway exactly (for example `172.17.0.1`, from
`docker network inspect bridge`), never a range such as `172.16.0.0/12`,
which trusts every container. Then sign in once and check **Logs**: the
addresses there should be your visitors', not `127.0.0.1` or the gateway's.

**Without a Tunnel.** Set SSL/TLS to **Full (strict)** with a Cloudflare
Origin CA certificate on this server, turn on **Authenticated Origin Pulls**,
and firewall the port so only Cloudflare's address ranges reach it. Never use
**Flexible**: Cloudflare would fetch the page over plain http, and the page's
JavaScript is what holds your keys.

**Dashboard settings.**

- Add a Cache Rule that bypasses the cache for the whole hostname, and turn
  on **Cache Deception Armor**. The server already sends `no-store`, and
  document ids have no dots, so nothing here looks like a file Cloudflare
  caches by extension; the rule makes sure.
- Turn off **Rocket Loader**, **Email Address Obfuscation** and automatic
  **Web Analytics** injection. Each one rewrites the page or adds script to
  it, and the page's content security policy refuses what they add.
- Add a rate-limiting rule on `POST /api/login*`, in front of the server's
  own limit.
- Keep challenges (Bot Fight Mode, Under Attack, managed challenges) off
  `/api/*`: the Go client and other services cannot answer one.
- Leave Cloudflare's own HSTS setting off: the server sends its own header
  when `secure_cookies` is on.

**What Cloudflare can see.** It terminates TLS, so it sees every request:
ciphertext, ids, the folder tree, API keys and session cookies, but never a
master key or a collection's keys. It also serves the web page, and can
change it, so for the browser it is now trusted the same way this server is
(see "Known limits"). The Go client does not run anything it is sent, so
Cloudflare is no more to it than the server is.
