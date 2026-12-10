package azurestore_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/resurgentech/icbfs/internal/objstore/azurestore"
)

// fakeTagged is Azure Blob Storage for a listing and a read, nothing else:
// container "c" holds two blobs, "whole" as one Put Blob leaves it and
// "parts" as a Put Block List of its blocks does, each with its tag. Get
// Blob Properties answers a blob's tag; List Blobs lists both with theirs.
type fakeTagged struct{ lists atomic.Int64 }

var taggedBlobs = []struct{ name, etag string }{
	{"p/parts", `"0x8DD18F2A1B2C3D4"`},
	{"p/whole", `"0x8DD18F2A0F0E0D0"`},
}

func (f *fakeTagged) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/"+fakeAccount+"/c" && q.Get("comp") == "list":
		f.lists.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><EnumerationResults ServiceEndpoint="http://fake/%s/" ContainerName="c"><Prefix>p/</Prefix><MaxResults>1000</MaxResults><Blobs>`, fakeAccount)
		for _, b := range taggedBlobs {
			fmt.Fprintf(w, `<Blob><Name>%s</Name><Properties><Last-Modified>Thu, 10 Dec 2026 05:00:00 GMT</Last-Modified><Etag>%s</Etag><Content-Length>3</Content-Length><BlobType>BlockBlob</BlobType></Properties><Metadata/></Blob>`,
				b.name, b.etag)
		}
		io.WriteString(w, `</Blobs><NextMarker/></EnumerationResults>`)
	case r.Method == http.MethodHead:
		for _, b := range taggedBlobs {
			if r.URL.Path == "/"+fakeAccount+"/c/"+b.name {
				w.Header().Set("ETag", b.etag)
				w.Header().Set("Content-Length", "3")
				w.Header().Set("Last-Modified", "Thu, 10 Dec 2026 05:00:00 GMT")
				w.Header().Set("x-ms-blob-type", "BlockBlob")
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		azureError(w, http.StatusNotFound, "BlobNotFound")
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
	}
}

// TestListedTagIsTheReadsTag: a plain listing gives each blob's tag, the
// same a read of the blob gives, for a blob written whole and one sent in
// blocks; and the listing costs one request, as before.
func TestListedTagIsTheReadsTag(t *testing.T) {
	f := &fakeTagged{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	key := base64.StdEncoding.EncodeToString([]byte("not-a-real-key-not-a-real-key!!!"))
	store, err := azurestore.New(srv.URL+"/"+fakeAccount+"/", fakeAccount, key, "c")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	listed, err := store.List(ctx, "p/")
	if err != nil {
		t.Fatal(err)
	}
	if n := f.lists.Load(); n != 1 {
		t.Fatalf("the listing took %d requests; want 1", n)
	}
	if len(listed) != len(taggedBlobs) {
		t.Fatalf("listed %+v; want %d blobs", listed, len(taggedBlobs))
	}
	for _, o := range listed {
		read, err := store.Head(ctx, o.Key)
		if err != nil {
			t.Fatal(err)
		}
		if o.ETag == "" || o.ETag != read.ETag {
			t.Errorf("%s: listed tag %q, a read's %q; want the same, not empty", o.Key, o.ETag, read.ETag)
		}
	}
}
