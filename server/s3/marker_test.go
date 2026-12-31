package s3

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/OpenListTeam/OpenList/v4/drivers/url_tree"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/gofakes3"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func TestS3MarkerDeleteMySQLQuotesKey(t *testing.T) {
	d, err := gorm.Open(mysql.New(mysql.Config{
		DSN: "user:pass@tcp(127.0.0.1:1)/db", SkipInitializeWithVersion: true,
	}), &gorm.Config{DryRun: true, DisableAutomaticPing: true, SkipDefaultTransaction: true})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := d.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	query := deleteS3MarkerQuery(d, "bucket", "dir/")
	if query.Error != nil {
		t.Fatal(query.Error)
	}
	const want = "DELETE FROM `s3_markers` WHERE `s3_markers`.`bucket` = ? AND `s3_markers`.`key` = ? AND `s3_markers`.`key_hash` = ?"
	if got := query.Statement.SQL.String(); got != want {
		t.Fatalf("MySQL marker delete = %q, want %q", got, want)
	}
}

func TestS3MarkerLifecycle(t *testing.T) {
	ctx := context.Background()
	b, _ := setupMultipartBackend(t)
	key := "marker-" + sanitizeTestName(t.Name()) + "/"

	if _, err := b.PutObject(ctx, "mp", key, map[string]string{"Content-Type": "application/octet-stream"}, strings.NewReader(""), 0); err != nil {
		t.Fatalf("PutObject marker: %v", err)
	}

	head, err := b.HeadObject(ctx, "mp", key)
	if err != nil {
		t.Fatalf("HeadObject marker: %v", err)
	}
	if head.Size != 0 || head.Metadata["Last-Modified"] == "" {
		t.Fatalf("HeadObject marker = %#v, want size 0 and modification time", head)
	}
	if head.Metadata["Content-Type"] != "application/octet-stream" {
		t.Fatalf("HeadObject marker Content-Type = %q, want application/octet-stream", head.Metadata["Content-Type"])
	}
	if head.Metadata["Content-Disposition"] == "" {
		t.Fatal("HeadObject marker has no Content-Disposition")
	}

	object, err := b.GetObject(ctx, "mp", key, nil)
	if err != nil {
		t.Fatalf("GetObject marker: %v", err)
	}
	body, err := io.ReadAll(object.Contents)
	_ = object.Contents.Close()
	if err != nil || len(body) != 0 {
		t.Fatalf("GetObject marker body = %q, err = %v", body, err)
	}
	if object.Metadata["Content-Type"] != "application/octet-stream" || object.Metadata["Content-Disposition"] == "" {
		t.Fatalf("GetObject marker metadata = %#v, want default content metadata", object.Metadata)
	}

	list, err := b.ListBucket(ctx, "mp", nil, gofakes3.ListBucketPage{MaxKeys: 10})
	if err != nil {
		t.Fatalf("ListBucket marker: %v", err)
	}
	if len(list.Contents) != 1 || list.Contents[0].Key != key {
		t.Fatalf("ListBucket marker = %#v, want %q", list.Contents, key)
	}

	if _, err := b.PutObject(ctx, "mp", key, nil, strings.NewReader("not empty"), int64(len("not empty"))); s3ErrorCode(err) != gofakes3.ErrInvalidArgument {
		t.Fatalf("non-empty marker error = %v, want InvalidArgument", err)
	}
	if _, err := b.DeleteObject(ctx, "mp", key); err != nil {
		t.Fatalf("DeleteObject marker: %v", err)
	}
	if _, err := b.HeadObject(ctx, "mp", key); s3ErrorCode(err) != gofakes3.ErrNoSuchKey {
		t.Fatalf("HeadObject after delete error = %v, want NoSuchKey", err)
	}
	list, err = b.ListBucket(ctx, "mp", nil, gofakes3.ListBucketPage{MaxKeys: 10})
	if err != nil {
		t.Fatalf("ListBucket after delete: %v", err)
	}
	if len(list.Contents) != 0 {
		t.Fatalf("ListBucket after delete = %#v, want empty", list.Contents)
	}
}

func TestS3MarkerMultipartCompletion(t *testing.T) {
	ctx := context.Background()
	b, _ := setupMultipartBackend(t)
	key := "multipart-marker-" + sanitizeTestName(t.Name()) + "/"

	uploadID, err := b.CreateMultipartUpload(ctx, "mp", key, nil)
	if err != nil {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	etag, err := b.UploadPart(ctx, "mp", key, uploadID, 1, 0, strings.NewReader(""))
	if err != nil {
		t.Fatalf("UploadPart: %v", err)
	}
	if _, _, err = b.CompleteMultipartUpload(ctx, "mp", key, uploadID, &gofakes3.CompleteMultipartUploadRequest{
		Parts: []gofakes3.CompletedPart{{PartNumber: 1, ETag: etag}},
	}); err != nil {
		t.Fatalf("CompleteMultipartUpload: %v", err)
	}
	if _, err = b.HeadObject(ctx, "mp", key); err != nil {
		t.Fatalf("HeadObject after multipart completion: %v", err)
	}
}

func TestS3NestedMarkerListing(t *testing.T) {
	ctx := context.Background()
	b, _ := setupMultipartBackend(t)
	key := "nested/marker/"
	if _, err := b.PutObject(ctx, "mp", key, nil, strings.NewReader(""), 0); err != nil {
		t.Fatalf("PutObject marker: %v", err)
	}

	list, err := b.ListBucket(ctx, "mp", &gofakes3.Prefix{HasPrefix: true, Prefix: "nested/"}, gofakes3.ListBucketPage{MaxKeys: 10})
	if err != nil {
		t.Fatalf("recursive ListBucket: %v", err)
	}
	if len(list.Contents) != 1 || list.Contents[0].Key != key {
		t.Fatalf("recursive listing = %#v, want %q", list.Contents, key)
	}

	delimited, err := b.ListBucket(ctx, "mp", &gofakes3.Prefix{HasPrefix: true, Prefix: "nested/", HasDelimiter: true, Delimiter: "/"}, gofakes3.ListBucketPage{MaxKeys: 10})
	if err != nil {
		t.Fatalf("delimited ListBucket: %v", err)
	}
	if len(delimited.Contents) != 0 || len(delimited.CommonPrefixes) != 1 || delimited.CommonPrefixes[0].Prefix != key {
		t.Fatalf("delimited listing = %#v, want common prefix %q", delimited, key)
	}
}

func TestS3MarkerHTTPTrailingSlashLifecycle(t *testing.T) {
	ctx := context.Background()
	_, _ = setupMultipartBackend(t)
	handler, err := NewServer(ctx)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	url := server.URL + "/mp/http-marker-" + sanitizeTestName(t.Name()) + "/"
	do := func(method string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(""))
		if err != nil {
			t.Fatalf("new %s request: %v", method, err)
		}
		req.ContentLength = 0
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s marker: %v", method, err)
		}
		return response
	}

	put := do(http.MethodPut)
	if put.StatusCode != http.StatusOK {
		t.Fatalf("PUT marker status = %d, want %d", put.StatusCode, http.StatusOK)
	}
	put.Body.Close()

	head := do(http.MethodHead)
	if head.StatusCode != http.StatusOK {
		t.Fatalf("HEAD marker status = %d, want %d", head.StatusCode, http.StatusOK)
	}
	head.Body.Close()

	get := do(http.MethodGet)
	body, readErr := io.ReadAll(get.Body)
	get.Body.Close()
	if get.StatusCode != http.StatusOK || readErr != nil || len(body) != 0 {
		t.Fatalf("GET marker status = %d, body = %q, err = %v", get.StatusCode, body, readErr)
	}

	deleteResponse := do(http.MethodDelete)
	if deleteResponse.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE marker status = %d, want %d", deleteResponse.StatusCode, http.StatusNoContent)
	}
	deleteResponse.Body.Close()

	head = do(http.MethodHead)
	if head.StatusCode != http.StatusNotFound {
		t.Fatalf("HEAD deleted marker status = %d, want %d", head.StatusCode, http.StatusNotFound)
	}
	head.Body.Close()
}

func TestS3MarkerHTTPExactKeyIsolation(t *testing.T) {
	ctx := context.Background()
	_, _ = setupMultipartBackend(t)
	handler, err := NewServer(ctx)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	baseURL := server.URL + "/mp/exact-key-isolation"
	put := func(url, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, strings.NewReader(body))
		if err != nil {
			t.Fatalf("new PUT request: %v", err)
		}
		req.ContentLength = int64(len(body))
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PUT request: %v", err)
		}
		return response
	}
	ordinary := put(baseURL, "ordinary")
	if ordinary.StatusCode != http.StatusOK {
		t.Fatalf("PUT ordinary status = %d, want %d", ordinary.StatusCode, http.StatusOK)
	}
	ordinary.Body.Close()
	marker := put(baseURL+"/", "")
	if marker.StatusCode != http.StatusOK {
		t.Fatalf("PUT marker status = %d, want %d", marker.StatusCode, http.StatusOK)
	}
	marker.Body.Close()

	deleteMarker := func() {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, baseURL+"/", nil)
		if err != nil {
			t.Fatalf("new DELETE request: %v", err)
		}
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("DELETE marker: %v", err)
		}
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("DELETE marker status = %d, want %d", response.StatusCode, http.StatusNoContent)
		}
		response.Body.Close()
	}
	deleteMarker()
	deleteMarker()

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		response, err := http.DefaultClient.Do(func() *http.Request {
			req, requestErr := http.NewRequestWithContext(ctx, method, baseURL+"/", nil)
			if requestErr != nil {
				t.Fatalf("new %s request: %v", method, requestErr)
			}
			return req
		}())
		if err != nil {
			t.Fatalf("%s marker after delete: %v", method, err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Fatalf("%s deleted marker status = %d, want %d", method, response.StatusCode, http.StatusNotFound)
		}
	}

	response, err := http.Get(baseURL)
	if err != nil {
		t.Fatalf("GET ordinary: %v", err)
	}
	body, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || readErr != nil || string(body) != "ordinary" {
		t.Fatalf("GET ordinary status = %d, body = %q, err = %v", response.StatusCode, body, readErr)
	}
}

func TestS3MarkerHTTPMultipleSlashes(t *testing.T) {
	setupMultipartBackend(t)
	server := newMarkerHTTPServer(t)
	bucketURL := server.URL + "/mp/"
	check := func(method, key string, want int) {
		t.Helper()
		response := doMarkerRequest(t, server.Client(), method, bucketURL+key, "")
		defer response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("%s %q status = %d, want %d", method, key, response.StatusCode, want)
		}
		if method == http.MethodGet && want == http.StatusOK {
			body, err := io.ReadAll(response.Body)
			if err != nil || len(body) != 0 {
				t.Fatalf("GET %q body = %q, err = %v", key, body, err)
			}
		}
	}
	for _, key := range []string{"a/", "a//", "/", "/a/"} {
		check(http.MethodPut, key, http.StatusOK)
		check(http.MethodHead, key, http.StatusOK)
	}
	check(http.MethodDelete, "a//", http.StatusNoContent)
	check(http.MethodDelete, "a//", http.StatusNoContent)
	check(http.MethodGet, "a//", http.StatusNotFound)
	for _, key := range []string{"a/", "/", "/a/"} {
		check(http.MethodGet, key, http.StatusOK)
	}
}

func TestS3MarkerHTTPResponseMetadata(t *testing.T) {
	setupMultipartBackend(t)
	server := newMarkerHTTPServer(t)
	bucketURL := server.URL + "/mp/"
	const key = "response-metadata/"
	put := doMarkerRequest(t, server.Client(), http.MethodPut, bucketURL+key, "")
	put.Body.Close()
	if put.StatusCode != http.StatusOK || put.Header.Get("ETag") != emptyObjectETag {
		t.Fatalf("PUT status = %d, ETag = %q", put.StatusCode, put.Header.Get("ETag"))
	}

	// A legacy row has no stored ETag and may have a non-UTC timestamp.
	modified := time.Date(2026, time.January, 2, 1, 2, 3, 0, time.FixedZone("UTC+8", 8*60*60))
	const legacyKey = "legacy-metadata/"
	if err := saveS3Marker(&model.S3Marker{Bucket: "mp", Key: legacyKey,
		KeyHash: s3KeyHash("mp", legacyKey), Modified: modified}); err != nil {
		t.Fatal(err)
	}
	for _, markerKey := range []string{key, legacyKey} {
		t.Run(markerKey, func(t *testing.T) {
			item := assertMarkerHTTPETag(t, server, markerKey, emptyObjectETag)
			if markerKey == legacyKey && !item.LastModified.Time.Equal(modified) {
				t.Errorf("LIST LastModified = %v, want %v", item.LastModified.Time, modified)
			}
			for _, method := range []string{http.MethodHead, http.MethodGet} {
				response := doMarkerRequest(t, server.Client(), method, bucketURL+markerKey, "")
				response.Body.Close()
				lastModified, err := http.ParseTime(response.Header.Get("Last-Modified"))
				if response.StatusCode != http.StatusOK || err != nil || !lastModified.Equal(item.LastModified.Time.Truncate(time.Second)) {
					t.Errorf("%s status = %d, Last-Modified = %v (err = %v), LIST LastModified = %v",
						method, response.StatusCode, lastModified, err, item.LastModified.Time)
				}
			}
		})
	}
}

func assertMarkerHTTPETag(t *testing.T, server *httptest.Server, key, etag string) gofakes3.Content {
	t.Helper()
	bucketURL := server.URL + "/mp/"
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		for header, want := range map[string]int{"If-Match": http.StatusOK, "If-None-Match": http.StatusNotModified} {
			req, err := http.NewRequest(method, bucketURL+key, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(header, etag)
			response, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != want || response.Header.Get("ETag") != etag {
				t.Errorf("%s %s: status = %d, ETag = %q; want %d, %s", method, header, response.StatusCode, response.Header.Get("ETag"), want, etag)
			}
		}
	}
	response := doMarkerRequest(t, server.Client(), http.MethodGet, bucketURL, "")
	defer response.Body.Close()
	var list struct{ Contents []gofakes3.Content }
	if err := xml.NewDecoder(response.Body).Decode(&list); response.StatusCode != http.StatusOK || err != nil {
		t.Fatalf("LIST status = %d, err = %v", response.StatusCode, err)
	}
	for _, item := range list.Contents {
		if item.Key == key {
			if item.ETag != etag {
				t.Errorf("LIST %q ETag = %q, want %s", key, item.ETag, etag)
			}
			return item
		}
	}
	t.Fatalf("LIST missing key %q", key)
	return gofakes3.Content{}
}

func TestS3RootSlashMarkerListing(t *testing.T) {
	ctx := context.Background()
	b, _ := setupMultipartBackend(t)
	if _, err := b.PutObject(ctx, "mp", "/", nil, strings.NewReader(""), 0); err != nil {
		t.Fatalf("PutObject root marker: %v", err)
	}

	list, err := b.ListBucket(ctx, "mp", nil, gofakes3.ListBucketPage{MaxKeys: 10})
	if err != nil {
		t.Fatalf("ListBucket root marker: %v", err)
	}
	found := false
	for _, item := range list.Contents {
		if item.Key == "/" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("ListBucket root marker = %#v, want key /", list.Contents)
	}
}

func TestS3MarkerCopyETag(t *testing.T) {
	ctx := context.Background()
	b, _ := setupMultipartBackend(t)
	source := "copy-source/"
	destination := "copy-destination/"
	if _, err := b.PutObject(ctx, "mp", source, nil, strings.NewReader(""), 0); err != nil {
		t.Fatalf("PutObject source marker: %v", err)
	}
	result, err := b.CopyObject(ctx, "mp", source, "mp", destination, nil)
	if err != nil {
		t.Fatalf("CopyObject marker: %v", err)
	}
	if result.ETag != emptyObjectETag {
		t.Fatalf("CopyObject marker ETag = %q, want %q", result.ETag, emptyObjectETag)
	}
	if _, err := b.HeadObject(ctx, "mp", destination); err != nil {
		t.Fatalf("HeadObject copied marker: %v", err)
	}
}

func TestS3MarkerHTTPCopyUsesExactSourceKey(t *testing.T) {
	setupMultipartBackend(t)
	server := newMarkerHTTPServer(t)
	client := server.Client()
	bucketURL := server.URL + "/mp/"

	put := func(key, body string) {
		t.Helper()
		resp := doMarkerRequest(t, client, http.MethodPut, bucketURL+key, body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT %s status = %d, want %d", key, resp.StatusCode, http.StatusOK)
		}
	}
	put("copy-empty", "")
	put("copy-pair", "ordinary")
	defer func() {
		for _, key := range []string{"copy-pair/", "copy-from-empty/", "copy-from-pair/", "copy-from-marker/"} {
			_ = deleteS3Marker("mp", key)
		}
	}()
	put("copy-pair/", "")

	for _, tt := range []struct {
		src, dst string
		status   int
	}{
		{"copy-empty", "copy-from-empty/", http.StatusOK},
		{"copy-pair", "copy-from-pair/", http.StatusBadRequest},
		{"copy-pair/", "copy-from-marker/", http.StatusOK},
	} {
		req, err := http.NewRequest(http.MethodPut, bucketURL+tt.dst, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Amz-Copy-Source", "/mp/"+tt.src)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil || resp.StatusCode != tt.status {
			t.Errorf("COPY %s to %s: status = %d, want %d, body = %q, read error = %v",
				tt.src, tt.dst, resp.StatusCode, tt.status, body, readErr)
		}

		head := doMarkerRequest(t, client, http.MethodHead, bucketURL+tt.dst, "")
		head.Body.Close()
		wantHead := http.StatusNotFound
		if tt.status == http.StatusOK {
			wantHead = http.StatusOK
		}
		if head.StatusCode != wantHead {
			t.Errorf("HEAD %s status = %d, want %d", tt.dst, head.StatusCode, wantHead)
		}
	}
}

func newMarkerHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	handler, err := NewServer(context.Background())
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func doMarkerRequest(t *testing.T, client *http.Client, method, url, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new %s request: %v", method, err)
	}
	req.ContentLength = int64(len(body))
	response, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return response
}

func TestS3MarkerHTTPGetSkipsSameNameFileRedirect(t *testing.T) {
	ctx := context.Background()
	mount := "/" + sanitizeTestName(t.Name())
	addition, err := json.Marshal(map[string]any{
		"url_structure": "a:1:https://example.com/a",
	})
	if err != nil {
		t.Fatalf("marshal url tree addition: %v", err)
	}
	if _, err := op.CreateStorage(ctx, model.Storage{
		Driver:    "UrlTree",
		MountPath: mount,
		Addition:  string(addition),
	}); err != nil {
		t.Fatalf("create url tree storage: %+v", err)
	}
	if err := op.SaveSettingItem(&model.SettingItem{
		Key:   conf.S3Buckets,
		Value: `[{"name":"rd","path":"` + mount + `"}]`,
	}); err != nil {
		t.Fatalf("save s3 buckets setting: %+v", err)
	}

	server := newMarkerHTTPServer(t)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	file := doMarkerRequest(t, client, http.MethodGet, server.URL+"/rd/a", "")
	file.Body.Close()
	if file.StatusCode != http.StatusFound {
		t.Fatalf("GET file status = %d, want %d", file.StatusCode, http.StatusFound)
	}

	put := doMarkerRequest(t, client, http.MethodPut, server.URL+"/rd/a/", "")
	put.Body.Close()
	if put.StatusCode != http.StatusOK {
		t.Fatalf("PUT marker status = %d, want %d", put.StatusCode, http.StatusOK)
	}
	t.Cleanup(func() { _ = deleteS3Marker("rd", "a/") })

	get := doMarkerRequest(t, client, http.MethodGet, server.URL+"/rd/a/", "")
	body, readErr := io.ReadAll(get.Body)
	get.Body.Close()
	if get.StatusCode != http.StatusOK || readErr != nil || len(body) != 0 {
		t.Fatalf("GET marker status = %d, location = %q, body = %q, err = %v",
			get.StatusCode, get.Header.Get("Location"), body, readErr)
	}
}

func TestS3MarkerHTTPMultipartKeepsTrailingSlash(t *testing.T) {
	_, localRoot := setupMultipartBackend(t)
	server := newMarkerHTTPServer(t)
	client := http.DefaultClient
	const key = "multipart-http-marker//"
	url := server.URL + "/mp/" + key

	create := doMarkerRequest(t, client, http.MethodPost, url+"?uploads", "")
	var initiated gofakes3.InitiateMultipartUpload
	decodeErr := xml.NewDecoder(create.Body).Decode(&initiated)
	create.Body.Close()
	if create.StatusCode != http.StatusOK || decodeErr != nil {
		t.Fatalf("initiate status = %d, err = %v", create.StatusCode, decodeErr)
	}

	if initiated.Key != key {
		t.Errorf("initiate Key = %q, want %q", initiated.Key, key)
	}
	uploadQuery := "?uploadId=" + string(initiated.UploadID)
	wrong := doMarkerRequest(t, client, http.MethodPut, strings.TrimSuffix(url, "/")+uploadQuery+"&partNumber=1", "")
	wrong.Body.Close()
	if wrong.StatusCode != http.StatusNotFound {
		t.Errorf("upload part with a different key: status = %d, want %d", wrong.StatusCode, http.StatusNotFound)
	}
	responseURL := server.URL + "/mp/" + initiated.Key
	part := doMarkerRequest(t, client, http.MethodPut, responseURL+uploadQuery+"&partNumber=1", "")
	part.Body.Close()
	if part.StatusCode != http.StatusOK {
		t.Fatalf("upload part status = %d, want %d", part.StatusCode, http.StatusOK)
	}

	listParts := doMarkerRequest(t, client, http.MethodGet, responseURL+uploadQuery, "")
	var listed gofakes3.ListMultipartUploadPartsResult
	decodeErr = xml.NewDecoder(listParts.Body).Decode(&listed)
	listParts.Body.Close()
	if listParts.StatusCode != http.StatusOK || decodeErr != nil || listed.Key != key {
		t.Fatalf("list parts status = %d, Key = %q, err = %v", listParts.StatusCode, listed.Key, decodeErr)
	}
	complete := doMarkerRequest(t, client, http.MethodPost, responseURL+uploadQuery,
		"<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+part.Header.Get("ETag")+"</ETag></Part></CompleteMultipartUpload>")
	var completed gofakes3.CompleteMultipartUploadResult
	decodeErr = xml.NewDecoder(complete.Body).Decode(&completed)
	complete.Body.Close()
	if complete.StatusCode != http.StatusOK || decodeErr != nil || completed.Key != key || completed.ETag == "" || completed.ETag == emptyObjectETag {
		t.Fatalf("complete status = %d, result = %#v, err = %v", complete.StatusCode, completed, decodeErr)
	}

	marker, err := getS3Marker("mp", key)
	if err != nil || marker == nil {
		t.Fatalf("marker after multipart = %#v, err = %v", marker, err)
	}
	if _, err := os.Stat(filepath.Join(localRoot, strings.TrimRight(key, "/"))); !os.IsNotExist(err) {
		t.Fatalf("multipart marker created a storage entry, stat err = %v", err)
	}
	assertMarkerHTTPETag(t, server, key, completed.ETag)

	put := doMarkerRequest(t, client, http.MethodPut, url, "")
	put.Body.Close()
	if put.StatusCode != http.StatusOK || put.Header.Get("ETag") != emptyObjectETag {
		t.Fatalf("overwrite marker: status = %d, ETag = %q", put.StatusCode, put.Header.Get("ETag"))
	}
	assertMarkerHTTPETag(t, server, key, emptyObjectETag)
}
