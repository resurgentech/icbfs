package s3store_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/resurgentech/icbfs/internal/objstore/s3store"
)

// fakeTagged is S3 for a listing and a read, nothing else: bucket "b"
// holds two objects, each with the tag S3 gives it, "whole" as a single
// PUT tags it (the content's MD5) and "parts" as a completed multipart
// upload does (an MD5 of the parts' MD5s, a dash, the part count). HEAD
// answers an object's tag; ListObjectsV2 lists both with theirs.
type fakeTagged struct{ lists atomic.Int64 }

var taggedObjects = []struct{ key, etag string }{
	{"p/whole", `"9e107d9d372bb6826bd81d3542a419d6"`},
	{"p/parts", `"d41d8cd98f00b204e9800998ecf8427e-3"`},
}

func (f *fakeTagged) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/b" && r.URL.Query().Get("list-type") == "2":
		f.lists.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>b</Name><Prefix>p/</Prefix><KeyCount>2</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>`)
		for _, o := range taggedObjects {
			fmt.Fprintf(w, `<Contents><Key>%s</Key><LastModified>2026-12-10T05:00:00.000Z</LastModified><ETag>%s</ETag><Size>3</Size><StorageClass>STANDARD</StorageClass></Contents>`,
				o.key, strings.ReplaceAll(o.etag, `"`, "&quot;"))
		}
		io.WriteString(w, `</ListBucketResult>`)
	case r.Method == http.MethodHead:
		for _, o := range taggedObjects {
			if r.URL.Path == "/b/"+o.key {
				w.Header().Set("ETag", o.etag)
				w.Header().Set("Content-Length", "3")
				w.Header().Set("Last-Modified", "Thu, 10 Dec 2026 05:00:00 GMT")
				w.Header().Set("x-amz-version-id", "v1")
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
	}
}

// TestListedTagIsTheReadsTag: a plain listing gives each object's tag,
// the same a read of the object gives, for an object written whole and
// one sent in parts; and the listing costs one request, as before.
func TestListedTagIsTheReadsTag(t *testing.T) {
	f := &fakeTagged{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: awscreds.NewStaticCredentialsProvider("test", "test", ""),
	})
	store := s3store.New(client, "b")
	ctx := context.Background()
	listed, err := store.List(ctx, "p/")
	if err != nil {
		t.Fatal(err)
	}
	if n := f.lists.Load(); n != 1 {
		t.Fatalf("the listing took %d requests; want 1", n)
	}
	if len(listed) != len(taggedObjects) {
		t.Fatalf("listed %+v; want %d objects", listed, len(taggedObjects))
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
