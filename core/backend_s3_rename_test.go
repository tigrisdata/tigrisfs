// Copyright 2026 Tigris Data, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package core

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/tigrisdata/tigrisfs/core/cfg"
)

type renameRequest struct {
	method string
	path   string
	source string
	rename string
}

func TestS3RenameBlobAsksTigrisToMoveTheObject(t *testing.T) {
	var mu sync.Mutex
	var seen []renameRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, renameRequest{
			method: r.Method,
			path:   r.URL.Path,
			source: r.Header.Get("X-Amz-Copy-Source"),
			rename: r.Header.Get("X-Tigris-Rename"),
		})
		fmt.Fprint(w, `<CopyObjectResult><ETag>"moved"</ETag></CopyObjectResult>`)
	}))
	defer server.Close()

	s, err := NewS3("testbucket", &cfg.FlagStorage{Endpoint: server.URL}, (&cfg.S3Config{
		Region: "us-east-1", AccessKey: "test", SecretKey: "test",
	}).Init())
	if err != nil {
		t.Fatal(err)
	}

	if _, err = s.RenameBlob(&RenameBlobInput{Source: "dir/old name", Destination: "dir/new"}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []renameRequest{{method: http.MethodPut, path: "/testbucket/dir/new", source: "testbucket/dir/old%20name", rename: "true"}}
	if len(seen) != 1 || seen[0] != want[0] {
		t.Errorf("requests = %+v, want %+v", seen, want)
	}
}

func TestS3InstantRenameFollowsTigrisEndpointFlag(t *testing.T) {
	for _, isTigris := range []bool{true, false} {
		s, err := NewS3("testbucket", &cfg.FlagStorage{Endpoint: "http://127.0.0.1:1", IsTigris: isTigris}, (&cfg.S3Config{
			Region: "us-east-1", AccessKey: "test", SecretKey: "test",
		}).Init())
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Capabilities().IsTigris; got != isTigris {
			t.Errorf("Capabilities().IsTigris = %v with flags.IsTigris = %v", got, isTigris)
		}
	}
}
