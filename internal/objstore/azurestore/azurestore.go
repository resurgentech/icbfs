package azurestore

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/resurgentech/icbfs/internal/objstore"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
)

// Store is Store on an Azure Blob Storage container, in an account
// with blob versioning on (icbfs's past views and trash rest on it). It
// maps S3's model onto Azure's:
//
//   - A delete leaves no delete marker on Azure, and no time of deletion,
//     which past views need. So Delete first writes a marker version (an
//     empty blob with markerKey in its metadata), then deletes the blob: the
//     marker is the newest version, from the time of the delete. A marker
//     that is current (a Delete cut short) reads as no blob.
//   - Undelete can't make an earlier version current again with its own
//     version ID, as S3 can: the newest version is copied to a new current
//     version, and the marker stays in the history between them.
//   - PutParts stages blocks, uploaded or copied on the server from a range
//     of a pinned version, and commits them under If-Match. Undelete's copy
//     of a whole version is the same staging, so both server-side copies
//     authorize their source one way: Put Block From URL takes no shared
//     key, so under the key the source URL carries a short-lived SAS for
//     that version, and under a token the request carries the token for
//     the source too.
//
// The store opens with the account's shared key (New) or with an Entra ID
// token credential (NewWithCredential): a person's sign-in, a service
// principal, a managed identity. Under a token the account's shared keys
// can be off; what the caller may do is then their role on the container.
//
// Azure returns metadata names in its own case: they're lowercased on
// reading, as icbfs's names are.
type Store struct {
	client    *container.Client
	cred      *azblob.SharedKeyCredential // under the key; nil under a token
	token     azcore.TokenCredential      // under a token; nil under the key
	container string
	keyPrefix string // see WithKeyPrefix
}

var _ objstore.Store = (*Store)(nil)

const (
	markerKey = "icbfs_delete_marker"
	// azureBlockSize is the size of the blocks Put streams a body in.
	azureBlockSize = 8 << 20
)

// New is a store on container in the storage account at
// serviceURL (https://ACCOUNT.blob.core.windows.net/, or Azurite's
// http://HOST:PORT/ACCOUNT/), with the account's shared key.
func New(serviceURL, account, key, containerName string) (*Store, error) {
	return NewWithTransport(serviceURL, account, key, containerName, nil)
}

// NewWithTransport is New with every request sent by transport (an
// *http.Client, say) instead of the SDK's own; nil is the SDK's own.
func NewWithTransport(serviceURL, account, key, containerName string, transport policy.Transporter) (*Store, error) {
	cred, err := azblob.NewSharedKeyCredential(account, key)
	if err != nil {
		return nil, err
	}
	var opts *azblob.ClientOptions
	if transport != nil {
		opts = &azblob.ClientOptions{ClientOptions: azcore.ClientOptions{Transport: transport}}
	}
	svc, err := azblob.NewClientWithSharedKeyCredential(serviceURL, cred, opts)
	if err != nil {
		return nil, err
	}
	return &Store{client: svc.ServiceClient().NewContainerClient(containerName), cred: cred, container: containerName}, nil
}

// NewWithCredential is a store on container in the storage account at
// serviceURL, authorizing every request with a token from cred: the
// azidentity credentials (a signed-in person, a service principal, a
// managed identity) or any other azcore.TokenCredential. The identity
// needs Storage Blob Data Reader on the container to read and Contributor
// to write; the account's shared keys may be off.
func NewWithCredential(serviceURL string, cred azcore.TokenCredential, containerName string) (*Store, error) {
	if cred == nil {
		return nil, errors.New("azurestore: no token credential")
	}
	svc, err := azblob.NewClient(serviceURL, cred, nil)
	if err != nil {
		return nil, err
	}
	return &Store{client: svc.ServiceClient().NewContainerClient(containerName), token: cred, container: containerName}, nil
}

// storageScope is the scope a token for Azure Storage is requested with,
// the same for every account.
const storageScope = "https://storage.azure.com/.default"

// source is how a server-side copy names and authorizes its source, one
// version of key: under the key a URL carrying a SAS good for an hour, as
// Put Block From URL takes no shared key; under a token the plain
// versioned URL and the token, for the request's copy-source
// authorization header.
func (s *Store) source(ctx context.Context, key, versionID string) (url string, auth *string, err error) {
	c, err := s.version(key, versionID)
	if err != nil {
		return "", nil, err
	}
	if s.token != nil {
		tok, err := s.token.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{storageScope}})
		if err != nil {
			return "", nil, fmt.Errorf("token for copy source %s: %w", key, err)
		}
		return c.URL(), to.Ptr("Bearer " + tok.Token), nil
	}
	q, err := sas.BlobSignatureValues{
		Protocol:      sas.ProtocolHTTPSandHTTP,
		ExpiryTime:    time.Now().UTC().Add(time.Hour),
		Permissions:   (&sas.BlobPermissions{Read: true}).String(),
		ContainerName: s.container,
		BlobName:      s.k(key),
		BlobVersion:   versionID,
	}.SignWithSharedKey(s.cred)
	if err != nil {
		return "", nil, err
	}
	return c.URL() + "&" + q.Encode(), nil, nil
}

// WithKeyPrefix is S3Store.WithKeyPrefix: every key kept under prefix,
// invisibly.
func (s *Store) WithKeyPrefix(prefix string) *Store {
	c := *s
	c.keyPrefix = prefix
	return &c
}

func (s *Store) k(key string) string { return s.keyPrefix + key }

func (s *Store) blob(key string) *blockblob.Client {
	return s.client.NewBlockBlobClient(s.k(key))
}

func (s *Store) version(key, versionID string) (*blockblob.Client, error) {
	return s.blob(key).WithVersionID(versionID)
}

// azureErr maps Azure's not-found and failed-condition errors to the
// sentinels objstore.IsNotFound and objstore.IsPreconditionFailed recognize.
func azureErr(op, key string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case bloberror.HasCode(err, bloberror.BlobNotFound, bloberror.ContainerNotFound):
		return fmt.Errorf("%s %s: %w (%v)", op, key, objstore.ErrNotFound, err)
	case bloberror.HasCode(err, bloberror.ConditionNotMet, bloberror.BlobAlreadyExists, bloberror.TargetConditionNotMet):
		return fmt.Errorf("%s %s: %w (%v)", op, key, objstore.ErrPreconditionFailed, err)
	}
	var re *azcore.ResponseError
	if errors.As(err, &re) {
		switch re.StatusCode {
		case 404:
			return fmt.Errorf("%s %s: %w (%v)", op, key, objstore.ErrNotFound, err)
		case 412:
			return fmt.Errorf("%s %s: %w (%v)", op, key, objstore.ErrPreconditionFailed, err)
		}
	}
	return fmt.Errorf("%s %s: %w", op, key, err)
}

func toAzureMeta(md map[string]string) map[string]*string {
	if len(md) == 0 {
		return nil
	}
	out := make(map[string]*string, len(md))
	for k, v := range md {
		out[k] = to.Ptr(v)
	}
	return out
}

func fromAzureMeta(md map[string]*string) map[string]string {
	out := make(map[string]string, len(md))
	for k, v := range md {
		if strings.EqualFold(k, markerKey) {
			continue
		}
		if v != nil {
			out[strings.ToLower(k)] = *v
		}
	}
	return out
}

func isMarker(md map[string]*string) bool {
	for k := range md {
		if strings.EqualFold(k, markerKey) {
			return true
		}
	}
	return false
}

func ifMatch(etag string) *blob.AccessConditions {
	if etag == "" {
		return nil
	}
	return &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfMatch: to.Ptr(azcore.ETag(etag))}}
}

func etagString(e *azcore.ETag) string {
	if e == nil {
		return ""
	}
	return string(*e)
}

func (s *Store) Put(ctx context.Context, key string, body io.Reader, metadata map[string]string, ifMatchETag string) (*objstore.Object, error) {
	resp, err := s.blob(key).UploadStream(ctx, body, &blockblob.UploadStreamOptions{
		BlockSize:        azureBlockSize,
		Metadata:         toAzureMeta(metadata),
		AccessConditions: ifMatch(ifMatchETag),
	})
	if err != nil {
		if ifMatchETag != "" && s.lostRace(ctx, key, ifMatchETag, err) {
			return nil, fmt.Errorf("put %s: %w (%v)", key, objstore.ErrPreconditionFailed, err)
		}
		return nil, azureErr("put", key, err)
	}
	return s.HeadVersion(ctx, key, deref(resp.VersionID))
}

func (s *Store) PutIfAbsent(ctx context.Context, key string, body io.Reader, metadata map[string]string) (*objstore.Object, error) {
	// A current delete marker is no blob, but If-None-Match: * sees it.
	if obj, err := s.blob(key).GetProperties(ctx, nil); err == nil && isMarker(obj.Metadata) {
		if err := s.dropCurrentMarker(ctx, key, etagString(obj.ETag)); err != nil {
			return nil, err
		}
	}
	resp, err := s.blob(key).UploadStream(ctx, body, &blockblob.UploadStreamOptions{
		BlockSize: azureBlockSize,
		Metadata:  toAzureMeta(metadata),
		AccessConditions: &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{
			IfNoneMatch: to.Ptr(azcore.ETagAny)}},
	})
	if err != nil {
		return nil, azureErr("put if absent", key, err)
	}
	return s.HeadVersion(ctx, key, deref(resp.VersionID))
}

// lostRace is S3Store.lostRace: a conditional write that failed without
// an answer from the server (a connection cut off) lost its race if key no
// longer matches ifMatch.
func (s *Store) lostRace(ctx context.Context, key, ifMatch string, err error) bool {
	var re *azcore.ResponseError
	if errors.As(err, &re) || ctx.Err() != nil {
		return false
	}
	head, herr := s.Head(ctx, key)
	return herr == nil && head.ETag != ifMatch
}

// dropCurrentMarker finishes a Delete cut short between its two steps.
func (s *Store) dropCurrentMarker(ctx context.Context, key, etag string) error {
	_, err := s.blob(key).Delete(ctx, &blob.DeleteOptions{AccessConditions: ifMatch(etag)})
	if err != nil && !bloberror.HasCode(err, bloberror.BlobNotFound, bloberror.ConditionNotMet) {
		return azureErr("delete", key, err)
	}
	return nil
}

func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, *objstore.Object, error) {
	return s.get(ctx, key, s.blob(key))
}

func (s *Store) GetVersion(ctx context.Context, key, versionID string) (io.ReadCloser, *objstore.Object, error) {
	c, err := s.version(key, versionID)
	if err != nil {
		return nil, nil, err
	}
	return s.get(ctx, key, c)
}

func (s *Store) GetIfChanged(ctx context.Context, key, etag string) (io.ReadCloser, *objstore.Object, bool, error) {
	body, obj, err := s.getWith(ctx, key, s.blob(key), &blob.DownloadStreamOptions{AccessConditions: &blob.AccessConditions{
		ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: to.Ptr(azcore.ETag(etag))}}})
	if errors.Is(err, errNotModified) {
		return nil, nil, false, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	return body, obj, true, nil
}

// errNotModified is a conditional read's 304, which Azure sends with the
// code ConditionNotMet, as it does a failed write's 412.
var errNotModified = errors.New("not modified")

func (s *Store) get(ctx context.Context, key string, c *blockblob.Client) (io.ReadCloser, *objstore.Object, error) {
	return s.getWith(ctx, key, c, nil)
}

func (s *Store) getWith(ctx context.Context, key string, c *blockblob.Client, opts *blob.DownloadStreamOptions) (io.ReadCloser, *objstore.Object, error) {
	// The SDK counts a 304 as a successful download with an empty body, so
	// the status has to be read off the raw response.
	var raw *http.Response
	resp, err := c.DownloadStream(runtime.WithCaptureResponse(ctx, &raw), opts)
	if err == nil && raw != nil && raw.StatusCode == http.StatusNotModified {
		if resp.Body != nil {
			resp.Body.Close()
		}
		return nil, nil, errNotModified
	}
	if re := (*azcore.ResponseError)(nil); errors.As(err, &re) && re.StatusCode == http.StatusNotModified {
		return nil, nil, errNotModified
	}
	if err != nil {
		return nil, nil, azureErr("get", key, err)
	}
	if isMarker(resp.Metadata) {
		resp.Body.Close()
		return nil, nil, fmt.Errorf("get %s: %w (deleted)", key, objstore.ErrNotFound)
	}
	return resp.Body, &objstore.Object{Key: key, VersionID: deref(resp.VersionID), ETag: etagString(resp.ETag),
		Size: deref(resp.ContentLength), LastModified: deref(resp.LastModified), Metadata: fromAzureMeta(resp.Metadata)}, nil
}

func (s *Store) Head(ctx context.Context, key string) (*objstore.Object, error) {
	return s.head(ctx, key, s.blob(key))
}

func (s *Store) HeadVersion(ctx context.Context, key, versionID string) (*objstore.Object, error) {
	if versionID == "" {
		return s.Head(ctx, key)
	}
	c, err := s.version(key, versionID)
	if err != nil {
		return nil, err
	}
	return s.head(ctx, key, c)
}

func (s *Store) head(ctx context.Context, key string, c *blockblob.Client) (*objstore.Object, error) {
	resp, err := c.GetProperties(ctx, nil)
	if err != nil {
		return nil, azureErr("head", key, err)
	}
	if isMarker(resp.Metadata) {
		return nil, fmt.Errorf("head %s: %w (deleted)", key, objstore.ErrNotFound)
	}
	return &objstore.Object{Key: key, VersionID: deref(resp.VersionID), ETag: etagString(resp.ETag),
		Size: deref(resp.ContentLength), LastModified: deref(resp.LastModified), Metadata: fromAzureMeta(resp.Metadata)}, nil
}

func (s *Store) History(ctx context.Context, key string) ([]objstore.Object, error) {
	all, err := s.listVersions(ctx, key)
	if err != nil {
		return nil, err
	}
	var out []objstore.Object
	for _, o := range all {
		if o.Key == key {
			out = append(out, o)
		}
	}
	return out, nil
}

func (s *Store) HistoryUnder(ctx context.Context, prefix string) ([]objstore.Object, error) {
	return s.listVersions(ctx, prefix)
}

// HistoryUnderFirst is one listing request of up to n versions under
// prefix (objstore.HistorySampler). A name whose versions are all
// previous ones (its blob deleted by something other than Delete, such as
// azcopy remove) is listed by those versions.
func (s *Store) HistoryUnderFirst(ctx context.Context, prefix string, n int32) ([]objstore.Object, error) {
	pager := s.client.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
		Prefix:     to.Ptr(s.k(prefix)),
		Include:    container.ListBlobsInclude{Versions: true, Metadata: true},
		MaxResults: to.Ptr(n),
	})
	if !pager.More() {
		return nil, nil
	}
	page, err := pager.NextPage(ctx)
	if err != nil {
		return nil, azureErr("list versions", prefix, err)
	}
	var out []objstore.Object
	for _, b := range page.Segment.BlobItems {
		o := objstore.Object{Key: strings.TrimPrefix(deref(b.Name), s.keyPrefix), VersionID: deref(b.VersionID), Deleted: isMarker(b.Metadata)}
		if b.Properties != nil && !o.Deleted {
			o.ETag = etagString(b.Properties.ETag)
			o.Size = deref(b.Properties.ContentLength)
		}
		if b.Properties != nil {
			o.LastModified = deref(b.Properties.LastModified)
		}
		out = append(out, o)
	}
	return out, nil
}

// listVersions lists every version under prefix: per key, newest first
// (version IDs are timestamps, so their order is the versions'), with
// markers as delete markers, and a key with no current version whose
// newest version isn't a marker (deleted by something other than Delete)
// given one, dated as that version.
func (s *Store) listVersions(ctx context.Context, prefix string) ([]objstore.Object, error) {
	type item struct {
		obj     objstore.Object
		current bool
	}
	byKey := map[string][]item{}
	var keys []string
	pager := s.client.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
		Prefix:     to.Ptr(s.k(prefix)),
		Include:    container.ListBlobsInclude{Versions: true, Metadata: true},
		MaxResults: to.Ptr(objstore.HistoryPageSize),
	})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, azureErr("list versions", prefix, err)
		}
		for _, b := range page.Segment.BlobItems {
			key := strings.TrimPrefix(deref(b.Name), s.keyPrefix)
			o := objstore.Object{Key: key, VersionID: deref(b.VersionID), Deleted: isMarker(b.Metadata)}
			if b.Properties != nil {
				o.ETag = etagString(b.Properties.ETag)
				o.Size = deref(b.Properties.ContentLength)
				o.LastModified = deref(b.Properties.LastModified)
			}
			if o.Deleted {
				o.ETag, o.Size = "", 0
			}
			if _, seen := byKey[key]; !seen {
				keys = append(keys, key)
			}
			byKey[key] = append(byKey[key], item{o, deref(b.IsCurrentVersion)})
		}
	}
	sort.Strings(keys)
	var out []objstore.Object
	for _, key := range keys {
		items := byKey[key]
		sort.Slice(items, func(i, j int) bool { return items[i].obj.VersionID > items[j].obj.VersionID })
		anyCurrent := false
		for _, it := range items {
			anyCurrent = anyCurrent || it.current
		}
		if !anyCurrent && len(items) > 0 && !items[0].obj.Deleted {
			out = append(out, objstore.Object{Key: key, Deleted: true, LastModified: items[0].obj.LastModified})
		}
		for _, it := range items {
			out = append(out, it.obj)
		}
	}
	return out, nil
}

func (s *Store) Delete(ctx context.Context, key string) error {
	// The marker records when; deleting the blob then makes it, the newest
	// version, no longer current. If another write lands between the two,
	// the blob isn't deleted: the write came after the delete.
	resp, err := s.blob(key).Upload(ctx, nopSeekCloser{bytes.NewReader(nil)}, &blockblob.UploadOptions{
		Metadata: map[string]*string{markerKey: to.Ptr("1")},
	})
	if err != nil {
		return azureErr("delete", key, err)
	}
	return s.dropCurrentMarker(ctx, key, etagString(resp.ETag))
}

// Undelete copies key's newest version back as its current version, if
// key is deleted. Azure can't make an earlier version current with its
// own version ID, as S3 can; the marker stays in the history, so a view of
// the time between it and the copy shows the deletion it was.
func (s *Store) Undelete(ctx context.Context, key string) error {
	history, err := s.History(ctx, key)
	if err != nil {
		return err
	}
	if len(history) == 0 || !history[0].Deleted {
		return nil
	}
	for _, v := range history[1:] {
		if !v.Deleted {
			return s.promote(ctx, key, v.VersionID)
		}
	}
	return nil // nothing before the deletion to bring back
}

// Erase deletes one version of key by its ID: a content version or a
// deletion's marker. Azure deletes only previous versions by ID; the
// current one is Delete's.
func (s *Store) Erase(ctx context.Context, key, versionID string) error {
	if versionID == "" {
		return nil // a deletion Azure dated itself has no entry of its own
	}
	if cur, err := s.blob(key).GetProperties(ctx, nil); err == nil && deref(cur.VersionID) == versionID && !isMarker(cur.Metadata) {
		return fmt.Errorf("erase %s: version %s is current", key, versionID)
	}
	c, err := s.version(key, versionID)
	if err != nil {
		return err
	}
	if _, err := c.Delete(ctx, nil); err != nil && !bloberror.HasCode(err, bloberror.BlobNotFound) {
		return azureErr("erase", key, err)
	}
	return nil
}

// EraseAll erases every version under prefix, a listing page at a time: it
// holds one page, however many there are. In each page it ends the current
// blobs first, which makes each a previous version (Azure deletes only
// previous versions by ID), then deletes every version the page lists.
// A blob whose older versions are on one page and whose current version
// is on a later one loses the older ones first, then the current one,
// ended and deleted in its own page.
//
// Each page is listed from the start of the prefix, not continued from the
// last page's marker, which names a place among entries now erased: what's
// left begins at the start. It costs one listing a page, as before. An
// entry the page before erased that is listed again means a delete did
// nothing, an error rather than a loop. Cut part way, it leaves what it
// hadn't reached (a blob ended but its versions not yet deleted reads as
// deleted); run again, it erases the rest.
func (s *Store) EraseAll(ctx context.Context, prefix string) error {
	var erased map[[2]string]struct{} // the page before, erased
	for {
		page, more, err := s.firstVersions(ctx, prefix)
		if err != nil {
			return azureErr("erase all", prefix, err)
		}
		for _, e := range page {
			if _, again := erased[e.id]; again {
				return fmt.Errorf("erase all under %q: %s version %s is still listed after it was erased", prefix, e.id[0], e.id[1])
			}
		}
		for _, e := range page {
			if !e.current {
				continue
			}
			if _, err := s.client.NewBlobClient(e.id[0]).Delete(ctx, nil); err != nil && !bloberror.HasCode(err, bloberror.BlobNotFound) {
				return azureErr("erase all", e.id[0], err)
			}
		}
		erased = make(map[[2]string]struct{}, len(page))
		for _, e := range page {
			c, err := s.client.NewBlobClient(e.id[0]).WithVersionID(e.id[1])
			if err != nil {
				return err
			}
			if _, err := c.Delete(ctx, nil); err != nil && !bloberror.HasCode(err, bloberror.BlobNotFound) {
				return azureErr("erase all", e.id[0], err)
			}
			erased[e.id] = struct{}{}
		}
		if !more {
			return nil
		}
	}
}

// listedVersion is a version as EraseAll lists it: its stored name and
// version ID, and whether it is the blob's current version.
type listedVersion struct {
	id      [2]string
	current bool
}

// firstVersions is the first page of versions under prefix and whether
// more follow. A page Azure sends empty with a marker (it may) is followed
// by its marker: nothing has been erased since it was listed.
func (s *Store) firstVersions(ctx context.Context, prefix string) ([]listedVersion, bool, error) {
	pager := s.client.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
		Prefix:     to.Ptr(s.k(prefix)),
		Include:    container.ListBlobsInclude{Versions: true},
		MaxResults: to.Ptr(objstore.HistoryPageSize),
	})
	for pager.More() {
		resp, err := pager.NextPage(ctx)
		if err != nil {
			return nil, false, err
		}
		page := make([]listedVersion, 0, len(resp.Segment.BlobItems))
		for _, b := range resp.Segment.BlobItems {
			page = append(page, listedVersion{[2]string{deref(b.Name), deref(b.VersionID)}, deref(b.IsCurrentVersion)})
		}
		if len(page) > 0 {
			return page, pager.More(), nil
		}
	}
	return nil, false, nil
}

// PartLimits are Azure's block limits: up to 4000 MiB a block, 50,000
// blocks, and no minimum.
func (s *Store) PartLimits() objstore.PartLimits {
	return objstore.PartLimits{Min: 1, Max: 4000 << 20, Count: 50000}
}

// promote makes version versionID of key current again, as a new version
// with its content and metadata: the version's bytes staged on the server
// as blocks, as PutParts stages a copied part, and committed with its
// metadata. (The asynchronous Copy Blob did this before; it has no way to
// authorize its source with a token, and the synchronous one stops at
// 256 MiB. Blocks have neither limit.)
func (s *Store) promote(ctx context.Context, key, versionID string) error {
	src, err := s.version(key, versionID)
	if err != nil {
		return err
	}
	props, err := src.GetProperties(ctx, nil)
	if err != nil {
		return azureErr("undelete", key, err)
	}
	url, auth, err := s.source(ctx, key, versionID)
	if err != nil {
		return err
	}
	bb := s.blob(key)
	const block = 4000 << 20
	var ids []string
	for off, size := int64(0), deref(props.ContentLength); off < size; off += block {
		id := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("icbfs-promote-%06d", len(ids))))
		if _, err := bb.StageBlockFromURL(ctx, id, url, &blockblob.StageBlockFromURLOptions{
			Range:                   blob.HTTPRange{Offset: off, Count: min(block, size-off)},
			CopySourceAuthorization: auth,
		}); err != nil {
			return azureErr("undelete", key, err)
		}
		ids = append(ids, id)
	}
	if _, err := bb.CommitBlockList(ctx, ids, &blockblob.CommitBlockListOptions{Metadata: props.Metadata}); err != nil {
		return azureErr("undelete", key, err)
	}
	return nil
}

func (s *Store) PutParts(ctx context.Context, key string, parts []objstore.Part, metadata map[string]string, ifMatchETag string) (*objstore.Object, error) {
	bb := s.blob(key)
	n := len(parts)
	stream := objstore.IsStream(parts)
	ids := newBlockIDs() // the call's own, of icbfs's length or the one stale blocks force (blockids.go)
	var copies []int     // the parts copied on the store's side, staged after the loop
	for i, p := range parts {
		if stream {
			// A stream of unknown length may end before its last part.
			_, ok, err := objstore.PartSize(p)
			if err != nil {
				return nil, fmt.Errorf("put parts %s: %w", key, err)
			}
			if !ok {
				n = i
				break
			}
		}
		if p.Body != nil {
			_, err := bb.StageBlock(ctx, ids.id(i), nopSeekCloser{p.Body}, nil)
			if err != nil && ids.repair(ctx, bb, err) {
				// Stale blocks of another id length (blockids.go): this
				// part again, from its start, under the ids they force.
				if _, serr := p.Body.Seek(0, io.SeekStart); serr == nil {
					_, err = bb.StageBlock(ctx, ids.id(i), nopSeekCloser{p.Body}, nil)
				}
			}
			if err != nil {
				return nil, azureErr("put parts", key, err)
			}
			continue
		}
		copies = append(copies, i)
	}
	// T82-10: the copies, objstore.CopyConcurrency at once (a block's place
	// in the blob is its place in the list committed, not when it was
	// staged). The first failure stops the rest; nothing is committed.
	if err := s.stageCopies(ctx, bb, key, parts, ids, copies); err != nil {
		return nil, err
	}
	list := make([]string, n)
	for i := range list {
		list[i] = ids.id(i)
	}
	resp, err := bb.CommitBlockList(ctx, list, &blockblob.CommitBlockListOptions{
		Metadata:         toAzureMeta(metadata),
		AccessConditions: ifMatch(ifMatchETag),
	})
	if err != nil {
		return nil, azureErr("put parts", key, err)
	}
	return s.HeadVersion(ctx, key, deref(resp.VersionID))
}

// stageCopies stages the copied parts of a PutParts (parts[i] for i in
// which), objstore.CopyConcurrency at once.
func (s *Store) stageCopies(ctx context.Context, bb *blockblob.Client, key string, parts []objstore.Part, ids *blockIDs, which []int) error {
	if len(which) == 0 {
		return nil
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make([]error, len(which))
	sem := make(chan struct{}, objstore.CopyConcurrency)
	var wg sync.WaitGroup
	for j, i := range which {
		sem <- struct{}{}
		if cctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(j, i int) {
			defer wg.Done()
			defer func() { <-sem }()
			p := parts[i]
			from := key
			if p.CopyKey != "" {
				from = p.CopyKey
			}
			src, auth, err := s.source(cctx, from, p.CopyVersion)
			if err == nil {
				opts := &blockblob.StageBlockFromURLOptions{
					Range:                   blob.HTTPRange{Offset: p.CopyOffset, Count: p.Size},
					CopySourceAuthorization: auth,
				}
				_, err = bb.StageBlockFromURL(cctx, ids.id(i), src, opts)
				if err != nil && ids.repair(cctx, bb, err) {
					// Stale blocks of another id length (blockids.go).
					_, err = bb.StageBlockFromURL(cctx, ids.id(i), src, opts)
				}
				if err != nil {
					// A missing source comes back as CannotVerifyCopySource, not
					// BlobNotFound; a Head of it says which it was. Staged blocks
					// are never committed, so nothing is written.
					if _, herr := s.HeadVersion(ctx, from, p.CopyVersion); objstore.IsNotFound(herr) {
						err = fmt.Errorf("put parts %s: copy from %s version %s: %w (%v)", key, from, p.CopyVersion, objstore.ErrNotFound, err)
					} else {
						err = azureErr("put parts", key, err)
					}
				}
			}
			if err != nil {
				errs[j] = err
				cancel()
			}
		}(j, i)
	}
	wg.Wait()
	var cancelled error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if errors.Is(err, context.Canceled) && ctx.Err() == nil {
			if cancelled == nil {
				cancelled = err
			}
			continue
		}
		return err
	}
	if cancelled != nil {
		return cancelled
	}
	return ctx.Err()
}

func (s *Store) List(ctx context.Context, prefix string) ([]objstore.Object, error) {
	var out []objstore.Object
	err := s.ListPages(ctx, prefix, func(page []objstore.Object) error {
		out = append(out, page...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// VersionsSince is key's versions dated at or after since, newest first
// (objstore.VersionsSincer). Azure lists one name's versions together but
// not newest first, so the listing ends at the first blob of another name
// (key's companions sort after it); only the versions since are held.
// Markers are passed over.
func (s *Store) VersionsSince(ctx context.Context, key string, since time.Time) ([]objstore.Object, error) {
	var out []objstore.Object
	pager := s.client.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
		Prefix:     to.Ptr(s.k(key)),
		Include:    container.ListBlobsInclude{Versions: true, Metadata: true},
		MaxResults: to.Ptr(objstore.HistoryPageSize),
	})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, azureErr("list versions", key, err)
		}
		past := false
		for _, b := range page.Segment.BlobItems {
			if strings.TrimPrefix(deref(b.Name), s.keyPrefix) != key {
				past = true
				break
			}
			if isMarker(b.Metadata) || b.Properties == nil {
				continue
			}
			o := objstore.Object{Key: key, VersionID: deref(b.VersionID), ETag: etagString(b.Properties.ETag),
				Size: deref(b.Properties.ContentLength), LastModified: deref(b.Properties.LastModified)}
			if !o.LastModified.Before(since) {
				out = append(out, o)
			}
		}
		if past {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VersionID > out[j].VersionID })
	return out, nil
}

// ListPages is List a page (one listing request, HistoryPageSize blobs,
// markers left out) at a time (objstore.PageLister).
func (s *Store) ListPages(ctx context.Context, prefix string, fn func([]objstore.Object) error) error {
	return s.ListPagesAfter(ctx, prefix, "", fn)
}

// ListPagesAfter is ListPages from the first blob after after
// (objstore.AfterLister): the listing starts there (StartFrom, which
// includes after itself, left out here).
func (s *Store) ListPagesAfter(ctx context.Context, prefix, after string, fn func([]objstore.Object) error) error {
	opts := &container.ListBlobsFlatOptions{
		Prefix:     to.Ptr(s.k(prefix)),
		Include:    container.ListBlobsInclude{Metadata: true},
		MaxResults: to.Ptr(objstore.HistoryPageSize),
	}
	if after != "" {
		opts.StartFrom = to.Ptr(s.k(after))
	}
	pager := s.client.NewListBlobsFlatPager(opts)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return azureErr("list", prefix, err)
		}
		var objs []objstore.Object
		for _, b := range page.Segment.BlobItems {
			if isMarker(b.Metadata) {
				continue
			}
			o := objstore.Object{Key: strings.TrimPrefix(deref(b.Name), s.keyPrefix)}
			if after != "" && o.Key <= after {
				continue
			}
			if b.Properties != nil {
				o.ETag = etagString(b.Properties.ETag)
				o.Size = deref(b.Properties.ContentLength)
				o.LastModified = deref(b.Properties.LastModified)
			}
			objs = append(objs, o)
		}
		if len(objs) > 0 {
			if err := fn(objs); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) ServerTime(ctx context.Context) (time.Time, error) {
	resp, err := s.client.GetProperties(ctx, nil)
	if err != nil {
		return time.Time{}, azureErr("server time", s.container, err)
	}
	if resp.Date == nil {
		return time.Time{}, errors.New("server time: no Date in the response")
	}
	return resp.Date.UTC(), nil
}

// nopSeekCloser gives an io.ReadSeeker the Close the SDK's uploads take.
type nopSeekCloser struct{ io.ReadSeeker }

func (nopSeekCloser) Close() error { return nil }

// deref is *p, or the zero value for nil.
func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
