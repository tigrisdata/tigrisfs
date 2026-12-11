package core

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobsa/fuse/fuseops"

	"github.com/tigrisdata/tigrisfs/core/cfg"
)

type fakeS3Part struct {
	data []byte
	etag string
}

// fakeObjectS3 is an in-memory S3 server for one bucket. Unlike a server that
// only answers, it keeps what is uploaded: multipart uploads become objects
// that can be read back in ranges and copied from, which a flush needs when
// it has to read a part back before it can write it again.
type fakeObjectS3 struct {
	mu       sync.Mutex
	objects  map[string][]byte
	uploads  map[string]map[int]fakeS3Part
	nextID   int
	nextETag int
	// zeroParts counts the uploaded parts that held only zeroes
	zeroParts int
	// completed counts the finished multipart uploads
	completed int
	// failed lists the requests that were refused
	failed []string
}

func newFakeObjectS3(t *testing.T) (*fakeObjectS3, *httptest.Server) {
	t.Helper()
	s := &fakeObjectS3{objects: map[string][]byte{}, uploads: map[string]map[int]fakeS3Part{}}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	return s, server
}

// byteRange parses "bytes=a-b" for an object of the given size.
func byteRange(header string, size int) (first, last int, ok bool) {
	ab := strings.SplitN(strings.TrimPrefix(header, "bytes="), "-", 2)
	if len(ab) != 2 {
		return 0, 0, false
	}
	first, err := strconv.Atoi(ab[0])
	if err != nil || first >= size {
		return 0, 0, false
	}
	last, err = strconv.Atoi(ab[1])
	if err != nil || last >= size {
		last = size - 1
	}
	return first, last, true
}

func (s *fakeObjectS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, readErr := io.ReadAll(r.Body)
	query := r.URL.Query()
	key := r.URL.Path
	s.mu.Lock()
	defer s.mu.Unlock()

	fail := func(status int, code string) {
		s.failed = append(s.failed, fmt.Sprintf("%s %s: %s", r.Method, r.URL, code))
		w.WriteHeader(status)
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>fake</Message></Error>", code)
	}
	if readErr != nil {
		fail(http.StatusBadRequest, "IncompleteBody")
		return
	}
	objectHeaders := func(size int) {
		w.Header().Set("Content-Length", strconv.Itoa(size))
		w.Header().Set("ETag", fmt.Sprintf(`"etag%d-1"`, s.completed))
		w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
	}

	switch {
	case r.Method == http.MethodPost && query.Has("uploads"):
		s.nextID++
		id := fmt.Sprintf("upload-%d", s.nextID)
		s.uploads[id] = map[int]fakeS3Part{}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)

	case r.Method == http.MethodPut && query.Has("partNumber"):
		parts := s.uploads[query.Get("uploadId")]
		if parts == nil {
			fail(http.StatusNotFound, "NoSuchUpload")
			return
		}
		number, err := strconv.Atoi(query.Get("partNumber"))
		if err != nil || number < 1 || number > 10000 {
			fail(http.StatusBadRequest, "InvalidArgument")
			return
		}
		s.nextETag++
		etag := fmt.Sprintf(`"part-%d"`, s.nextETag)
		source := r.Header.Get("X-Amz-Copy-Source")
		if source == "" {
			parts[number] = fakeS3Part{body, etag}
			if len(bytes.Trim(body, "\x00")) == 0 {
				s.zeroParts++
			}
			w.Header().Set("ETag", etag)
			return
		}
		// UploadPartCopy
		source, _ = url.PathUnescape(source)
		object, ok := s.objects["/"+strings.TrimPrefix(source, "/")]
		if !ok {
			fail(http.StatusNotFound, "NoSuchKey")
			return
		}
		first, last := 0, len(object)-1
		if header := r.Header.Get("X-Amz-Copy-Source-Range"); header != "" {
			if first, last, ok = byteRange(header, len(object)); !ok {
				fail(http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
				return
			}
		}
		parts[number] = fakeS3Part{bytes.Clone(object[first : last+1]), etag}
		fmt.Fprintf(w, "<CopyPartResult><ETag>%s</ETag></CopyPartResult>", etag)

	case r.Method == http.MethodPost && query.Has("uploadId"):
		parts := s.uploads[query.Get("uploadId")]
		if parts == nil {
			fail(http.StatusNotFound, "NoSuchUpload")
			return
		}
		var request struct {
			Parts []struct {
				PartNumber int    `xml:"PartNumber"`
				ETag       string `xml:"ETag"`
			} `xml:"Part"`
		}
		if err := xml.Unmarshal(body, &request); err != nil {
			fail(http.StatusBadRequest, "MalformedXML")
			return
		}
		var object []byte
		previous := 0
		for _, p := range request.Parts {
			if p.PartNumber <= previous {
				fail(http.StatusBadRequest, "InvalidPartOrder")
				return
			}
			part, ok := parts[p.PartNumber]
			if !ok || p.ETag != part.etag {
				fail(http.StatusBadRequest, "InvalidPart")
				return
			}
			object = append(object, part.data...)
			previous = p.PartNumber
		}
		s.objects[key] = object
		delete(s.uploads, query.Get("uploadId"))
		s.completed++
		fmt.Fprintf(w, `<CompleteMultipartUploadResult><ETag>"etag%d-%d"</ETag></CompleteMultipartUploadResult>`,
			s.completed, len(request.Parts))

	case r.Method == http.MethodDelete && query.Has("uploadId"):
		delete(s.uploads, query.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)

	case r.Method == http.MethodPut:
		s.objects[key] = body
		w.Header().Set("ETag", `"object"`)

	case r.Method == http.MethodHead:
		object, ok := s.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		objectHeaders(len(object))

	case r.Method == http.MethodGet && strings.Count(key, "/") >= 2:
		object, ok := s.objects[key]
		if !ok {
			fail(http.StatusNotFound, "NoSuchKey")
			return
		}
		first, last, status := 0, len(object)-1, http.StatusOK
		if header := r.Header.Get("Range"); header != "" {
			if first, last, ok = byteRange(header, len(object)); !ok {
				fail(http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
				return
			}
			status = http.StatusPartialContent
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, len(object)))
		}
		objectHeaders(last - first + 1)
		w.WriteHeader(status)
		_, _ = w.Write(object[first : last+1])

	case r.Method == http.MethodGet:
		fmt.Fprint(w, "<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>")

	case r.Method == http.MethodDelete:
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)

	default:
		fail(http.StatusBadRequest, "InvalidRequest")
	}
}

// TestWritePreallocatedFileUnderMemoryPressure sets the size of a new file
// first, as a program that preallocates its output does, and then writes more
// data into it than the memory limit allows, keeping the file open. It runs
// the real file system and S3 backend against a fake S3 server.
//
// This used to hang. Under memory pressure the flusher uploads the part that
// is being written, zero-filled to its full length, and drops it from memory.
// The writes that follow into that part cannot be flushed, because the rest
// of the part now only exists in an unfinished multipart upload. And the
// upload could not be finished, because the fully zero parts ahead of the
// writer were never flushed while the file was open: the step of
// sendUploadParts that is meant to flush them looped over the wrong list. So
// the dirty data that could not be flushed grew up to the memory limit, and
// the writer waited for memory forever.
//
// The test checks that the writer finishes, that fully zero parts were
// uploaded while the file was still open, and that the object on the server
// has the data that was written, including data written over parts that had
// already been uploaded and dropped from memory.
func TestWritePreallocatedFileUnderMemoryPressure(t *testing.T) {
	// A regressed writer can stay blocked even after filesystem shutdown.
	// Run the workload in a child so it cannot outlive a failed test.
	const childEnv = "TIGRISFS_TEST_PREALLOCATED_CHILD"
	if os.Getenv(childEnv) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWritePreallocatedFileUnderMemoryPressure$", "-test.timeout=45s")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("preallocated write: %v\n%s", err, output)
		}
		return
	}

	const (
		MiB          = 1024 * 1024
		partSize     = 5 * MiB
		fileParts    = 12 // the file is preallocated to 60 MiB
		writtenParts = 8  // the first 40 MiB are written, the rest stays a hole
		// The first part stays in memory until the upload is finished, so
		// with this limit there is never room for a whole second part:
		// every part runs into the limit while it is being written,
		// whatever the timing of the flusher.
		memoryLimit = 8 * MiB
		deadline    = 30 * time.Second
	)

	s3, server := newFakeObjectS3(t)

	flags := cfg.DefaultFlags()
	flags.Endpoint = server.URL
	flags.MemoryLimit = memoryLimit
	config := (&cfg.S3Config{
		Region: "us-east-1", RegionSet: true, AccessKey: "test", SecretKey: "test",
		// Start without probing the bucket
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

	// A write or a flush that needs memory waits for the next wake-up of the
	// flusher. On a mount, other activity sends those wake-ups. Here nothing
	// would once every goroutine is waiting, and the test could get stuck
	// for that separate reason, so send them from the side.
	stopWakeups := make(chan struct{})
	defer close(stopWakeups)
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopWakeups:
				return
			case <-ticker.C:
				fs.WakeupFlusher()
			}
		}
	}()

	root := fs.getInodeOrDie(fuseops.RootInodeID)
	inode, fh, err := root.Create("file")
	if err != nil {
		t.Fatal(err)
	}

	// expected is what the object has to contain in the end. Only the
	// writer goroutine touches it until that goroutine is done.
	expected := make([]byte, fileParts*partSize)
	write := func(offset int, seed byte) error {
		data := make([]byte, MiB)
		for i := range data {
			// never zero, so written data cannot pass for a hole
			data[i] = byte(offset>>20)*7 + byte(i%251) + seed | 1
		}
		copy(expected[offset:], data)
		return fh.WriteFile(int64(offset), data, true)
	}

	var step atomic.Value
	step.Store("starting")
	var zeroPartsWhileOpen, completedWhileOpen int
	done := make(chan error, 1)
	go func() {
		done <- func() error {
			step.Store("preallocating")
			if err := inode.SetAttributes(PUInt64(fileParts*partSize), nil, nil, nil, nil); err != nil {
				return err
			}
			for offset := 0; offset < writtenParts*partSize; offset += MiB {
				step.Store(fmt.Sprintf("writing at %d MiB", offset>>20))
				if err := write(offset, 1); err != nil {
					return err
				}
			}
			// Write over the middle of parts that were already uploaded
			for part := 1; part < writtenParts; part++ {
				offset := part*partSize + 2*MiB
				step.Store(fmt.Sprintf("overwriting at %d MiB", offset>>20))
				if err := write(offset, 99); err != nil {
					return err
				}
			}
			s3.mu.Lock()
			zeroPartsWhileOpen, completedWhileOpen = s3.zeroParts, s3.completed
			s3.mu.Unlock()
			step.Store("flushing after the last write")
			fh.Release()
			return inode.SyncFile()
		}()
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%v: %v", step.Load(), err)
		}
	case <-time.After(deadline):
		t.Fatalf("the writer is stuck %v after %v: %d of %d bytes of buffer memory in use, %d waiting for memory",
			step.Load(), deadline, atomic.LoadInt64(&fs.bufferPool.cur), fs.bufferPool.max, atomic.LoadInt32(&fs.wantFree))
	}

	s3.mu.Lock()
	defer s3.mu.Unlock()
	if len(s3.failed) != 0 {
		t.Errorf("the server refused requests: %v", s3.failed)
	}
	if zeroPartsWhileOpen == 0 {
		t.Errorf("no fully zero part was uploaded while the file was open (%d uploads finished by then)",
			completedWhileOpen)
	}
	object := s3.objects["/testbucket/file"]
	if !bytes.Equal(object, expected) {
		at := "its end"
		for i := 0; i < len(object) && i < len(expected); i += MiB {
			end := min(i+MiB, len(object), len(expected))
			if !bytes.Equal(object[i:end], expected[i:end]) {
				at = fmt.Sprintf("%d MiB", i>>20)
				break
			}
		}
		t.Errorf("the object is %d bytes and differs from the %d bytes written, first at %s",
			len(object), len(expected), at)
	}
}
