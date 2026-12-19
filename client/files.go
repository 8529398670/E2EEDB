package client

import (
	context "context"
	errors "errors"
	fmt "fmt"
	hash "hash"
	io "io"

	blake2b "golang.org/x/crypto/blake2b"
)

// Attachments (README.md, "Files"). A file is cut into parts, each sealed as
// a document of its own in the collection, and described by a File: keep that
// in the document the file belongs to.

// filePartPrefix starts a part's document id: "_file_" , the file's id , "_"
// and the part's number.
const filePartPrefix = "_file_"

// filePartBytes is how much of the file one part holds: two fit in one
// request at the server's default limits.
const filePartBytes = 360000

// filesAtOnce is how many parts one request asks for or deletes.
const filesAtOnce = 20

// File says where an attachment is and what it must come out as. Its JSON is
// the same as the browser client's.
type File struct {
	ID         string `json:"file"`
	Collection string `json:"collection"`
	Size       int64  `json:"size"`
	// Part is how many bytes each part holds; the last may be shorter.
	Part int `json:"part"`
	// Hash is the BLAKE2b-256 of the whole file, base64.
	Hash string `json:"hash"`
	Name string `json:"name,omitempty"`
	Type string `json:"type,omitempty"`
}

func ( file File ) refs() ( refs []Ref , err error ) {
	if file.Size < 0 || file.Part < 1 || ValidDocID( file.ID ) == false { return nil , ErrCorrupt }
	count := ( file.Size + int64( file.Part ) - 1 ) / int64( file.Part )
	if count > 1 << 20 { return nil , ErrCorrupt }
	for at := int64( 0 ) ; at < count ; at++ {
		refs = append( refs , Ref{ Collection: file.Collection , ID: partID( file.ID , at ) } )
	}
	return
}

func partID( file string , at int64 ) string { return fmt.Sprintf( "%s%s_%d" , filePartPrefix , file , at ) }

func fileHash() ( sum hash.Hash ) {
	sum , err := blake2b.New256( nil )
	if err != nil { panic( err ) }
	return
}

// PutFile encrypts everything content has and stores it in collection. name
// and content_type are only remembered in the File. It holds one part in
// memory at a time. If it fails, what it had stored is deleted again.
func ( client *Client ) PutFile( ctx context.Context , collection string , name string , content_type string , content io.Reader , options ...WriteOption ) ( file File , err error ) {
	file = File{ ID: NewID() , Collection: collection , Part: filePartBytes , Name: name , Type: content_type }
	defer func() {
		if err == nil { return }
		// Also when ctx is what ended it.
		client.DeleteFile( context.WithoutCancel( ctx ) , file )
		file = File{}
	}()
	sum := fileHash()
	part := make( []byte , filePartBytes )
	for at := int64( 0 ) ; ; at++ {
		read , read_err := io.ReadFull( content , part )
		if read_err != nil && errors.Is( read_err , io.EOF ) == false && errors.Is( read_err , io.ErrUnexpectedEOF ) == false { return file , read_err }
		if read > 0 {
			sum.Write( part[ :read ] )
			file.Size += int64( read )
			if err = client.putPart( ctx , collection , partID( file.ID , at ) , part[ :read ] , options ); err != nil { return }
		}
		if read < len( part ) { break }
	}
	file.Hash = b64.EncodeToString( sum.Sum( nil ) )
	return
}

func ( client *Client ) putPart( ctx context.Context , collection string , id string , part []byte , options []WriteOption ) ( err error ) {
	options = append( append( []WriteOption{} , options... ) , MustNotExist() )
	for attempt := 0 ; ; attempt++ {
		_ , err = client.set( ctx , collection , id , part , options )
		if attempt > 0 || errors.Is( err , ErrStaleKey ) == false { return }
		client.forget()
	}
}

// GetFile fetches, checks and decrypts file into out. Use what out got only
// once it has answered without an error: the last check covers the whole
// file.
func ( client *Client ) GetFile( ctx context.Context , file File , out io.Writer ) ( err error ) {
	refs , err := file.refs()
	if err != nil { return }
	sum := fileHash()
	left := file.Size
	for len( refs ) > 0 {
		group := refs[ :min( len( refs ) , filesAtOnce ) ]
		refs = refs[ len( group ): ]
		err = client.readMany( ctx , group , func( ref Ref , _ Meta , envelope string ) error {
			if envelope == "" { return ErrNotFound }
			sealed , decode_err := b64.DecodeString( envelope )
			if decode_err != nil { return ErrCorrupt }
			part , open_err := client.openEnvelope( ctx , ref.Collection , ref.ID , sealed )
			if open_err != nil { return open_err }
			if int64( len( part ) ) != min( left , int64( file.Part ) ) { return ErrCorrupt }
			left -= int64( len( part ) )
			sum.Write( part )
			_ , write_err := out.Write( part )
			return write_err
		} )
		if err != nil { return }
	}
	if b64.EncodeToString( sum.Sum( nil ) ) != file.Hash { err = ErrCorrupt }
	return
}

// DeleteFile deletes an attachment's parts. Deleting the document that names
// the file does not, so do both. Parts already gone are fine.
func ( client *Client ) DeleteFile( ctx context.Context , file File ) ( err error ) {
	refs , err := file.refs()
	if err != nil { return }
	for len( refs ) > 0 {
		group := refs[ :min( len( refs ) , filesAtOnce ) ]
		refs = refs[ len( group ): ]
		ops := []Op{}
		for _ , ref := range group { ops = append( ops , DeleteOp( ref.Collection , ref.ID ) ) }
		results , batch_err := client.Batch( ctx , ops )
		if batch_err != nil { return batch_err }
		for _ , result := range results {
			if result.Err != nil && errors.Is( result.Err , ErrNotFound ) == false { return result.Err }
		}
	}
	return
}
