package core

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jacobsa/fuse/fuseops"

	"github.com/tigrisdata/tigrisfs/core/cfg"
)

// s3Request is one request the fake S3 server received: what it was and the
// user metadata (x-amz-meta-*) it carried.
type s3Request struct {
	what string
	meta map[string]string
}

// newMetadataRecordingS3 starts a fake S3 server that accepts uploads and
// records, for every request, the user metadata sent with it.
func newMetadataRecordingS3(t *testing.T) (*httptest.Server, func() []s3Request) {
	t.Helper()
	var mu sync.Mutex
	var requests []s3Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		query := r.URL.Query()
		var what string
		switch {
		case r.Method == http.MethodPost && query.Has("uploads"):
			what = "CreateMultipartUpload"
			fmt.Fprint(w, "<InitiateMultipartUploadResult><UploadId>upload</UploadId></InitiateMultipartUploadResult>")
		case r.Method == http.MethodPut && query.Has("partNumber"):
			what = "UploadPart"
			w.Header().Set("ETag", `"part"`)
		case r.Method == http.MethodPost && query.Has("uploadId"):
			what = "CompleteMultipartUpload"
			fmt.Fprint(w, `<CompleteMultipartUploadResult><ETag>"object-2"</ETag></CompleteMultipartUploadResult>`)
		case r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "":
			what = "CopyObject"
			fmt.Fprint(w, `<CopyObjectResult><ETag>"object"</ETag></CopyObjectResult>`)
		case r.Method == http.MethodPut:
			what = "PutObject"
			w.Header().Set("ETag", `"object"`)
		case r.Method == http.MethodHead:
			what = "HeadObject"
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet:
			what = "ListObjects"
			fmt.Fprint(w, "<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>")
		case r.Method == http.MethodDelete:
			what = "Delete"
			w.WriteHeader(http.StatusNoContent)
		default:
			what = "unexpected " + r.Method
			w.WriteHeader(http.StatusBadRequest)
		}
		meta := map[string]string{}
		for name, values := range r.Header {
			if key, ok := strings.CutPrefix(name, "X-Amz-Meta-"); ok && len(values) > 0 {
				meta[strings.ToLower(key)] = values[0]
			}
		}
		mu.Lock()
		requests = append(requests, s3Request{what: what, meta: meta})
		mu.Unlock()
	}))
	t.Cleanup(server.Close)
	return server, func() []s3Request {
		mu.Lock()
		defer mu.Unlock()
		return append([]s3Request(nil), requests...)
	}
}

// TestUploadSendsUserMetadata creates a file, sets an extended attribute on
// it, writes it and flushes it, through the real file system and the real S3
// backend, against a fake S3 server. The attribute is user metadata of the
// object and is set before any data is written, so the request that uploads
// the object has to carry it.
//
// A file above SinglePartMB is flushed with a multipart upload, which can
// only take its metadata in CreateMultipartUpload.
func TestUploadSendsUserMetadata(t *testing.T) {
	const MiB = 1024 * 1024
	tests := []struct {
		description string
		sizeMiB     int
		// expectedUpload is the request that has to carry the metadata
		expectedUpload string
	}{
		{description: "single-part upload of a 1 MiB file", sizeMiB: 1, expectedUpload: "PutObject"},
		{description: "multipart upload of a 6 MiB file", sizeMiB: 6, expectedUpload: "CreateMultipartUpload"},
	}

	for _, tc := range tests {
		t.Run(tc.description, func(t *testing.T) {
			server, recorded := newMetadataRecordingS3(t)

			flags := cfg.DefaultFlags()
			flags.Endpoint = server.URL
			config := (&cfg.S3Config{
				Region: "us-east-1", RegionSet: true, AccessKey: "test", SecretKey: "test",
				// Start without probing the bucket: the fake only serves uploads
				NoDetect: true, NoExpireMultipart: true,
			}).Init()
			flags.Backend = config
			fs, err := newGoofys(context.Background(), "testbucket", flags,
				func(bucket string, flags *cfg.FlagStorage) (StorageBackend, error) {
					return NewS3(bucket, flags, config)
				})
			if err != nil {
				t.Fatal(err)
			}
			defer fs.Shutdown()

			root := fs.getInodeOrDie(fuseops.RootInodeID)
			inode, fh, err := root.Create("file")
			if err != nil {
				t.Fatal(err)
			}
			// Set the attribute before any data is written, so it is pending
			// whenever the flusher starts the upload.
			if err := inode.SetXattr("user.color", []byte("blue"), 0); err != nil {
				t.Fatal(err)
			}
			chunk := make([]byte, MiB)
			for i := range chunk {
				chunk[i] = byte(i)
			}
			for i := 0; i < tc.sizeMiB; i++ {
				if err := fh.WriteFile(int64(i)*MiB, chunk, true); err != nil {
					t.Fatal(err)
				}
			}
			fh.Release()
			if err := inode.SyncFile(); err != nil {
				t.Fatalf("SyncFile: %v", err)
			}

			// The upload request itself has to carry the attribute. A later
			// request that adds it, such as a metadata copy, does not count.
			var seen []string
			uploads, uploadsWithMetadata := 0, 0
			for _, r := range recorded() {
				seen = append(seen, fmt.Sprintf("%s%v", r.what, r.meta))
				if r.what == tc.expectedUpload {
					uploads++
					if r.meta["color"] == "blue" {
						uploadsWithMetadata++
					}
				}
			}
			if uploads == 0 {
				t.Fatalf("no %s request, so this did not test the intended upload; requests: %v",
					tc.expectedUpload, seen)
			}
			inode.mu.Lock()
			dirty := inode.userMetadataDirty
			inode.mu.Unlock()
			if uploadsWithMetadata != uploads {
				t.Errorf("%d of %d %s requests carried x-amz-meta-color; "+
					"userMetadataDirty = %d (0 means nothing is left to send); requests: %v",
					uploadsWithMetadata, uploads, tc.expectedUpload, dirty, seen)
			}
		})
	}
}
