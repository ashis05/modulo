//go:build integration

package cratebrowser

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
	"github.com/minio/minio-go/v7"
)

type in = contracts.CrateRequestInput

func TestListFoldersAndPages(t *testing.T) {
	e := newEnv(t)
	c := e.crate("lister", 100)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i := 0; i < 450; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			e.put(c, fmt.Sprintf("many/f%04d.txt", i), "text/plain", "x")
		}(i)
	}
	wg.Wait()
	e.put(c, "root.txt", "text/plain", "hello")
	e.put(c, "docs/a/x.txt", "text/plain", "x")
	e.put(c, "docs/b/y.txt", "text/plain", "yy")

	root := e.ok(c, in{Op: contracts.CrateOpList})
	if len(root.Folders) != 2 || root.Folders[0] != "docs/" || root.Folders[1] != "many/" || len(root.Entries) != 1 || root.Entries[0].Key != "root.txt" || root.Entries[0].Size != 5 {
		t.Fatalf("root: %+v", root)
	}
	docs := e.ok(c, in{Op: contracts.CrateOpList, Prefix: "docs/"})
	if len(docs.Folders) != 2 || len(docs.Entries) != 0 {
		t.Fatalf("docs: %+v", docs)
	}
	// 450 objects, pages of 200: 200 + 200 + 50 with a cursor between.
	var got, pages int
	cursor := ""
	for {
		p := e.ok(c, in{Op: contracts.CrateOpList, Prefix: "many/", Cursor: cursor})
		pages++
		got += len(p.Entries)
		if p.NextCursor == "" {
			break
		}
		if len(p.Entries) != contracts.CratePageSize {
			t.Fatalf("short middle page: %d", len(p.Entries))
		}
		cursor = p.NextCursor
	}
	if got != 450 || pages != 3 {
		t.Fatalf("pages=%d objects=%d", pages, got)
	}
	// page_size is capped at 200 and honoured below it
	small := e.ok(c, in{Op: contracts.CrateOpList, Prefix: "many/", PageSize: 7})
	if len(small.Entries) != 7 || small.NextCursor == "" {
		t.Fatalf("page size: %d", len(small.Entries))
	}
	big := e.ok(c, in{Op: contracts.CrateOpList, Prefix: "many/", PageSize: 5000})
	if len(big.Entries) != contracts.CratePageSize {
		t.Fatalf("cap: %d", len(big.Entries))
	}
	// the row keeps metadata only
	row := e.row(e.submit(c, in{Op: contracts.CrateOpList}, e.dev).id)
	if row.SealedInput == nil {
		t.Fatal("a queued request holds its input until it is opened")
	}
	e.noSecretsInLogs()
}

func TestHeadSearchMkdir(t *testing.T) {
	e := newEnv(t)
	c := e.crate("misc", 100)
	e.put(c, "reports/2026/jan.csv", "text/csv", "a,b")
	e.put(c, "reports/2026/feb.csv", "text/csv", "a,b,c")
	e.put(c, "other.txt", "text/plain", "o")

	h := e.ok(c, in{Op: contracts.CrateOpHead, Key: "reports/2026/jan.csv"})
	if h.Head == nil || h.Head.Key != "reports/2026/jan.csv" || h.Head.Size != 3 || h.Head.ContentType != "text/csv" || h.Head.LastModified == "" {
		t.Fatalf("head: %+v", h.Head)
	}
	e.refusedWith(c, in{Op: contracts.CrateOpHead, Key: "nope"}, e.dev, "refused", contracts.CrateErrNotFound)

	s := e.ok(c, in{Op: contracts.CrateOpSearch, Query: "reports/"})
	if len(s.Entries) != 2 || len(s.Folders) != 0 {
		t.Fatalf("search: %+v", s)
	}

	e.ok(c, in{Op: contracts.CrateOpMkdir, Prefix: "reports/", Key: "archive"})
	l := e.ok(c, in{Op: contracts.CrateOpList, Prefix: "reports/"})
	if len(l.Folders) != 2 || l.Folders[0] != "reports/2026/" || l.Folders[1] != "reports/archive/" {
		t.Fatalf("after mkdir: %+v", l.Folders)
	}
	// the new folder lists as empty, without its own marker
	if in := e.ok(c, in{Op: contracts.CrateOpList, Prefix: "reports/archive/"}); len(in.Entries) != 0 || len(in.Folders) != 0 {
		t.Fatalf("empty folder: %+v", in)
	}
	// search does not show folder markers as files
	if s := e.ok(c, in{Op: contracts.CrateOpSearch, Query: "reports/archive"}); len(s.Entries) != 0 {
		t.Fatalf("marker in search: %+v", s.Entries)
	}
	e.refusedWith(c, in{Op: contracts.CrateOpMkdir, Key: "a/b"}, e.dev, "refused", contracts.CrateErrBadKey)
	e.refusedWith(c, in{Op: contracts.CrateOpMkdir, Prefix: "no-slash", Key: "x"}, e.dev, "refused", contracts.CrateErrBadKey)
}

func TestBadKeys(t *testing.T) {
	e := newEnv(t)
	c := e.crate("keys", 100)
	hostile := []string{"", "/lead", "a\x00b", "a\nb", "a\u0085b", "a\x7fb", strings.Repeat("k", 1025)}
	for _, k := range hostile {
		if k == "" {
			continue
		}
		e.refusedWith(c, in{Op: contracts.CrateOpHead, Key: k}, e.dev, "refused", contracts.CrateErrBadKey)
		e.refusedWith(c, in{Op: contracts.CrateOpDownload, Key: k}, e.dev, "refused", contracts.CrateErrBadKey)
		e.refusedWith(c, in{Op: contracts.CrateOpUpload, Key: k, Size: 1}, e.dev, "refused", contracts.CrateErrBadKey)
		e.refusedWith(c, in{Op: contracts.CrateOpList, Prefix: k}, e.dev, "refused", contracts.CrateErrBadKey)
	}
	e.refusedWith(c, in{Op: contracts.CrateOpDelete, Keys: []string{"ok", "a\x00b"}}, e.dev, "refused", contracts.CrateErrBadKey)
	// ".." is plain bytes and fine
	e.ok(c, in{Op: contracts.CrateOpMkdir, Key: ".."})
	// a hostile name never reached the log
	if strings.Contains(e.logs.String(), "lead") || strings.Contains(e.logs.String(), "kkkk") {
		t.Fatal("an object key reached the log")
	}
}

func TestDeleteOneAndByPrefix(t *testing.T) {
	e := newEnv(t)
	c := e.crate("deleter", 100)
	cl := e.browseClient(c)
	exists := func(key string) bool {
		_, err := cl.StatObject(context.Background(), c.S3Name.String, key, minio.StatObjectOptions{})
		return err == nil
	}
	e.put(c, "one.txt", "text/plain", "1")
	e.put(c, "keep.txt", "text/plain", "2")
	d := e.ok(c, in{Op: contracts.CrateOpDelete, Keys: []string{"one.txt"}})
	if d.Count != 1 || d.Bytes != 1 || exists("one.txt") || !exists("keep.txt") {
		t.Fatalf("delete one: %+v", d)
	}

	for i := 0; i < 5; i++ {
		e.put(c, fmt.Sprintf("tmp/sub/f%d.txt", i), "text/plain", "abc")
	}
	// the first call counts and refuses
	b := e.refusedWith(c, in{Op: contracts.CrateOpDelete, Prefix: "tmp/", DeletePrefix: true}, e.dev, "refused", contracts.CrateErrNeedsConfirm)
	if b.Count != 5 || b.ErrorCode != contracts.CrateErrNeedsConfirm {
		t.Fatalf("needs_confirm body: %+v", b)
	}
	// the row records the code and the count, not the keys
	r := e.submit(c, in{Op: contracts.CrateOpDelete, Prefix: "tmp/", DeletePrefix: true, Confirm: 4}, e.dev)
	e.run(r)
	if row := e.row(r.id); row.ErrorCode.String != contracts.CrateErrNeedsConfirm || row.RowCount.Int32 != 5 {
		t.Fatalf("wrong confirm: %+v", row)
	}
	if !exists("tmp/sub/f0.txt") {
		t.Fatal("deleted without the right count")
	}
	// with the right count it runs
	d = e.ok(c, in{Op: contracts.CrateOpDelete, Prefix: "tmp/", DeletePrefix: true, Confirm: 5})
	if d.Count != 5 || d.Bytes != 15 || exists("tmp/sub/f0.txt") || !exists("keep.txt") {
		t.Fatalf("delete prefix: %+v", d)
	}
	// a folder with a single object needs no count
	e.put(c, "solo/x.txt", "text/plain", "x")
	if d := e.ok(c, in{Op: contracts.CrateOpDelete, Prefix: "solo/", DeletePrefix: true}); d.Count != 1 {
		t.Fatalf("solo: %+v", d)
	}
	// a prefix must be a folder
	e.refusedWith(c, in{Op: contracts.CrateOpDelete, Prefix: "keep", DeletePrefix: true}, e.dev, "refused", contracts.CrateErrBadKey)
	e.refusedWith(c, in{Op: contracts.CrateOpDelete, DeletePrefix: true}, e.dev, "refused", contracts.CrateErrBadKey)
}

func TestSingleUploadAndReadBack(t *testing.T) {
	e := newEnv(t)
	c := e.crate("single", 100)
	u := e.ok(c, in{Op: contracts.CrateOpUpload, Key: "up/hello.txt", ContentType: "text/plain", Size: 5})
	if u.URL == "" || u.ExpiresAt == "" {
		t.Fatalf("upload: %+v", u)
	}
	exp, _ := time.Parse(time.RFC3339, u.ExpiresAt)
	if d := time.Until(exp); d < 280*time.Second || d > 301*time.Second {
		t.Fatalf("expiry %s", d)
	}
	pu, _ := url.Parse(u.URL)
	if pu.Query().Get("X-Amz-Expires") != "300" || !strings.Contains(pu.Query().Get("X-Amz-SignedHeaders"), "host") {
		t.Fatalf("presign query: %v", pu.Query())
	}
	resp, _ := e.fetch("PUT", u.URL, strings.NewReader("hello"))
	if resp.StatusCode != 200 {
		t.Fatalf("PUT: %d", resp.StatusCode)
	}
	if h := e.ok(c, in{Op: contracts.CrateOpHead, Key: "up/hello.txt"}); h.Head.Size != 5 {
		t.Fatalf("head: %+v", h.Head)
	}
	// the URL signs one object and one verb
	other := strings.Replace(u.URL, "up%2Fhello.txt", "up%2Fother.txt", 1)
	if other == u.URL {
		other = strings.Replace(u.URL, "up/hello.txt", "up/other.txt", 1)
	}
	if resp, _ := e.fetch("PUT", other, strings.NewReader("x")); resp.StatusCode != 403 {
		t.Fatalf("another object on the same URL: %d", resp.StatusCode)
	}
	if resp, _ := e.fetch("GET", u.URL, nil); resp.StatusCode != 403 {
		t.Fatalf("another verb on the same URL: %d", resp.StatusCode)
	}
	// over the single-upload size
	e.refusedWith(c, in{Op: contracts.CrateOpUpload, Key: "big", Size: contracts.CrateSingleUploadMax + 1}, e.dev, "refused", contracts.CrateErrTooLarge)
}

func TestMultipartUpload(t *testing.T) {
	e := newEnv(t)
	c := e.crate("multi", 100)
	const mib = 1 << 20
	sizes := []int{5 * mib, 5 * mib, 1 * mib}
	total := 11 * mib
	begin := e.ok(c, in{Op: contracts.CrateOpUploadBegin, Key: "big/data.bin", ContentType: "application/octet-stream", Size: int64(total)})
	if begin.UploadID == "" {
		t.Fatal("no upload id")
	}
	parts := e.ok(c, in{Op: contracts.CrateOpUploadPart, Key: "big/data.bin", UploadID: begin.UploadID, Parts: []int{1, 2, 3}})
	if len(parts.URLs) != 3 {
		t.Fatalf("part urls: %d", len(parts.URLs))
	}
	var done []contracts.CrateCompletedPart
	for i, p := range parts.URLs {
		if p.Number != i+1 {
			t.Fatalf("part order: %+v", p)
		}
		resp, _ := e.fetch("PUT", p.URL, strings.NewReader(strings.Repeat("z", sizes[i])))
		if resp.StatusCode != 200 || resp.Header.Get("ETag") == "" {
			t.Fatalf("part %d: %d", p.Number, resp.StatusCode)
		}
		done = append(done, contracts.CrateCompletedPart{Number: p.Number, ETag: strings.Trim(resp.Header.Get("ETag"), `"`)})
	}
	// a made-up upload id gets no URL
	e.refusedWith(c, in{Op: contracts.CrateOpUploadPart, Key: "big/data.bin", UploadID: "nope", Parts: []int{1}}, e.dev, "refused", contracts.CrateErrNotFound)
	fin := e.ok(c, in{Op: contracts.CrateOpUploadComplete, Key: "big/data.bin", UploadID: begin.UploadID, Done: done})
	if fin.Count != 1 || fin.Bytes != int64(total) {
		t.Fatalf("complete: %+v", fin)
	}
	h := e.ok(c, in{Op: contracts.CrateOpHead, Key: "big/data.bin"})
	if h.Head.Size != int64(total) {
		t.Fatalf("object: %+v", h.Head)
	}
	// and it is downloadable
	dl := e.ok(c, in{Op: contracts.CrateOpDownload, Key: "big/data.bin"})
	resp, body := e.fetch("GET", dl.URL, nil)
	if resp.StatusCode != 200 || len(body) != total {
		t.Fatalf("download: %d %d", resp.StatusCode, len(body))
	}
	// bad completions
	e.refusedWith(c, in{Op: contracts.CrateOpUploadComplete, Key: "x", UploadID: "u", Done: []contracts.CrateCompletedPart{{Number: 1, ETag: "a"}, {Number: 1, ETag: "b"}}}, e.dev, "refused", contracts.CrateErrBadRequest)
	e.refusedWith(c, in{Op: contracts.CrateOpUploadPart, Key: "x", UploadID: "u", Parts: make([]int, 21)}, e.dev, "refused", contracts.CrateErrBadRequest)
	e.refusedWith(c, in{Op: contracts.CrateOpUploadPart, Key: "x", UploadID: "u", Parts: []int{0}}, e.dev, "refused", contracts.CrateErrBadRequest)
	e.noSecretsInLogs()
}

func TestUploadAbort(t *testing.T) {
	e := newEnv(t)
	c := e.crate("aborter", 100)
	begin := e.ok(c, in{Op: contracts.CrateOpUploadBegin, Key: "a.bin", Size: 1 << 20})
	cl := e.browseClient(c)
	n := func() int {
		cnt := 0
		for u := range cl.ListIncompleteUploads(context.Background(), c.S3Name.String, "", true) {
			if u.Err != nil {
				t.Fatal(u.Err)
			}
			cnt++
		}
		return cnt
	}
	if n() != 1 {
		t.Fatalf("uploads: %d", n())
	}
	e.ok(c, in{Op: contracts.CrateOpUploadAbort, Key: "a.bin", UploadID: begin.UploadID})
	if n() != 0 {
		t.Fatal("the upload is still open")
	}
	// idempotent
	e.ok(c, in{Op: contracts.CrateOpUploadAbort, Key: "a.bin", UploadID: begin.UploadID})
}

func TestQuotaExceededAtUploadBegin(t *testing.T) {
	e := newEnv(t)
	c := e.crate("tiny", 100) // 100 MiB
	e.refusedWith(c, in{Op: contracts.CrateOpUploadBegin, Key: "huge.bin", Size: 101 << 20}, e.dev, "refused", contracts.CrateErrQuotaExceeded)
	// the single upload checks it too once the crate holds data
	e.put(c, "fill.bin", "application/octet-stream", strings.Repeat("f", 4<<20))
	if _, err := e.pool.Exec(context.Background(), `UPDATE buckets SET quota_mb = 100 WHERE id = $1`, c.ID); err != nil {
		t.Fatal(err)
	}
	e.ok(c, in{Op: contracts.CrateOpUploadBegin, Key: "fits.bin", Size: 90 << 20})
	e.refusedWith(c, in{Op: contracts.CrateOpUploadBegin, Key: "huge.bin", Size: 97 << 20}, e.dev, "refused", contracts.CrateErrQuotaExceeded)
}

// Below the free-space floor begin, part and the single upload answer low_disk.
func TestUploadsRefusedBelowTheFloor(t *testing.T) {
	e := newEnv(t)
	c := e.crate("lowdisk", 100)
	begin := e.ok(c, in{Op: contracts.CrateOpUploadBegin, Key: "a.bin", Size: 1 << 20})
	e.svc.FreeFloorBytes = 1 << 60
	defer func() { e.svc.FreeFloorBytes = 0 }()
	e.refusedWith(c, in{Op: contracts.CrateOpUploadBegin, Key: "b.bin", Size: 1 << 20}, e.dev, "failed", contracts.CrateErrLowDisk)
	e.refusedWith(c, in{Op: contracts.CrateOpUpload, Key: "c.bin", Size: 10}, e.dev, "failed", contracts.CrateErrLowDisk)
	e.refusedWith(c, in{Op: contracts.CrateOpUploadPart, Key: "a.bin", UploadID: begin.UploadID, Parts: []int{1}}, e.dev, "failed", contracts.CrateErrLowDisk)
}

func TestDownloadForcesAttachment(t *testing.T) {
	e := newEnv(t)
	c := e.crate("downloads", 100)
	e.put(c, "dir/Report \"Q1\".html", "text/html", "<script>alert(1)</script>")
	dl := e.ok(c, in{Op: contracts.CrateOpDownload, Key: "dir/Report \"Q1\".html"})
	q := mustQuery(t, dl.URL)
	if !strings.HasPrefix(q.Get("response-content-disposition"), "attachment") {
		t.Fatalf("no attachment override: %q", q.Get("response-content-disposition"))
	}
	if q.Get("response-cache-control") != "no-store" {
		t.Fatalf("presigned GET must ask for no-store: %q", q.Get("response-cache-control"))
	}
	resp, body := e.fetch("GET", dl.URL, nil)
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", resp.Header.Get("Cache-Control"))
	}
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") || resp.Header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("download headers: %d %q %q", resp.StatusCode, resp.Header.Get("Content-Disposition"), resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(body), "alert(1)") {
		t.Fatal("body")
	}
	// a looser override on the signed URL is refused
	loose := strings.Replace(dl.URL, "attachment", "inline", 1)
	if resp, _ := e.fetch("GET", loose, nil); resp.StatusCode == 200 {
		t.Fatal("a tampered override was accepted")
	}
	e.refusedWith(c, in{Op: contracts.CrateOpDownload, Key: "missing"}, e.dev, "refused", contracts.CrateErrNotFound)
}

func TestPreviewAllowlist(t *testing.T) {
	e := newEnv(t)
	c := e.crate("previews", 100)
	e.put(c, "page.html", "text/html", "<h1>x</h1>")
	e.put(c, "page.png", "text/html", "<h1>named like an image</h1>")
	e.put(c, "logo.svg", "image/svg+xml", "<svg onload=alert(1)/>")
	e.put(c, "data.xml", "application/xml", "<a/>")
	e.put(c, "pic.png", "image/png", "PNGDATA")
	e.put(c, "note.txt", "text/plain", "hi")
	e.put(c, "unlabelled.json", "application/octet-stream", `{"a":1}`)
	e.put(c, "doc.pdf", "application/pdf", "%PDF-1.4")
	e.refusedWith(c, in{Op: contracts.CrateOpPreview, Key: "doc.pdf"}, e.dev, "refused", contracts.CrateErrNoPreview)

	for _, k := range []string{"page.html", "page.png", "logo.svg", "data.xml"} {
		b := e.refusedWith(c, in{Op: contracts.CrateOpPreview, Key: k}, e.dev, "refused", contracts.CrateErrNoPreview)
		if b.URL != "" {
			t.Fatalf("%s got a preview URL", k)
		}
	}
	for k, want := range map[string]string{
		"pic.png": "image/png", "note.txt": "text/plain; charset=utf-8",
		"unlabelled.json": "application/json",
	} {
		p := e.ok(c, in{Op: contracts.CrateOpPreview, Key: k})
		resp, _ := e.fetch("GET", p.URL, nil)
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != want || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "inline") {
			t.Fatalf("%s: %d %q %q", k, resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"))
		}
	}
	// the forced type cannot be swapped for html on the signed URL
	p := e.ok(c, in{Op: contracts.CrateOpPreview, Key: "pic.png"})
	if resp, _ := e.fetch("GET", strings.Replace(p.URL, "image%2Fpng", "text%2Fhtml", 1), nil); resp.StatusCode == 200 {
		t.Fatal("a tampered content type was accepted")
	}
}

func TestRoleRecheck(t *testing.T) {
	e := newEnv(t)
	c := e.crate("roles", 100)
	e.put(c, "f.txt", "text/plain", "x")
	// a viewer may see a crate, not browse it
	e.refusedWith(c, in{Op: contracts.CrateOpList}, e.viewer, "refused", contracts.CrateErrForbidden)
	e.refusedWith(c, in{Op: contracts.CrateOpDownload, Key: "f.txt"}, e.viewer, "refused", contracts.CrateErrForbidden)
	e.refusedWith(c, in{Op: contracts.CrateOpUpload, Key: "u", Size: 1}, e.viewer, "refused", contracts.CrateErrForbidden)
	e.refusedWith(c, in{Op: contracts.CrateOpDelete, Keys: []string{"f.txt"}}, e.viewer, "refused", contracts.CrateErrForbidden)
	// somebody with no role in the project
	e.refusedWith(c, in{Op: contracts.CrateOpList}, e.outside, "refused", contracts.CrateErrForbidden)
	e.refusedWith(c, in{Op: contracts.CrateOpMkdir, Key: "d"}, e.outside, "refused", contracts.CrateErrForbidden)
	// a requester who lost access since the panel queued the request
	r := e.submit(c, in{Op: contracts.CrateOpList}, e.dev)
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM memberships WHERE project_id=$1 AND user_id=$2`, e.project, e.dev); err != nil {
		t.Fatal(err)
	}
	e.run(r)
	if row := e.row(r.id); row.Status != "refused" || row.ErrorCode.String != contracts.CrateErrForbidden {
		t.Fatalf("removed member: %+v", row)
	}
	// nothing was deleted
	if _, err := e.browseClient(c).StatObject(context.Background(), c.S3Name.String, "f.txt", minio.StatObjectOptions{}); err != nil {
		t.Fatal("the object is gone")
	}
	// the job type must match the stored mode
	r = e.submit(c, in{Op: contracts.CrateOpList}, e.owner)
	r.job.Type = string(contracts.JobCrateWrite)
	if err := e.h.Write(context.Background(), r.job); err != nil {
		t.Fatal(err)
	}
	if row := e.row(r.id); row.Status != "refused" {
		t.Fatalf("a read run as a write: %+v", row)
	}
	// a request for another project's job is refused
	r = e.submit(c, in{Op: contracts.CrateOpList}, e.owner)
	if _, err := e.pool.Exec(context.Background(), `UPDATE jobs SET project_id = NULL WHERE id = $1`, r.job.ID); err != nil {
		t.Fatal(err)
	}
	r.job.ProjectID.Valid = false
	e.run(r)
	if row := e.row(r.id); row.Status != "refused" {
		t.Fatalf("job without a project: %+v", row)
	}
}

func TestNeededActions(t *testing.T) {
	has := func(op contracts.CrateOp, a string) bool {
		for _, x := range neededActions(op) {
			if x == a {
				return true
			}
		}
		return false
	}
	for _, op := range contracts.CrateOps {
		switch {
		case op == contracts.CrateOpDelete:
			if !has(op, "crate.delete_object") || !has(op, "crate.upload") {
				t.Fatalf("delete needs both actions: %v", neededActions(op))
			}
		case op.IsWrite():
			if !has(op, "crate.upload") || has(op, "crate.delete_object") {
				t.Fatalf("%s: %v", op, neededActions(op))
			}
		default:
			if !has(op, "crate.browse") || len(neededActions(op)) != 1 {
				t.Fatalf("%s: %v", op, neededActions(op))
			}
		}
	}
}

func TestAnotherCratesUploadAndKeyAreUseless(t *testing.T) {
	e := newEnv(t)
	a := e.crate("crate-a", 100)
	b := e.crate("crate-b", 100)
	begin := e.ok(a, in{Op: contracts.CrateOpUploadBegin, Key: "x.bin", Size: 1 << 20})
	// A's upload id means nothing in B
	e.refusedWith(b, in{Op: contracts.CrateOpUploadPart, Key: "x.bin", UploadID: begin.UploadID, Parts: []int{1}}, e.dev, "refused", contracts.CrateErrNotFound)
	e.refusedWith(b, in{Op: contracts.CrateOpUploadComplete, Key: "x.bin", UploadID: begin.UploadID, Done: []contracts.CrateCompletedPart{{Number: 1, ETag: "e"}}}, e.dev, "refused", contracts.CrateErrNotFound)
	// a URL for A cannot be pointed at B: the browse key of A has no access there
	e.put(a, "secret.txt", "text/plain", "a-only")
	e.put(b, "secret.txt", "text/plain", "b-only")
	dl := e.ok(a, in{Op: contracts.CrateOpDownload, Key: "secret.txt"})
	swapped := strings.Replace(dl.URL, "/"+a.S3Name.String+"/", "/"+b.S3Name.String+"/", 1)
	if swapped == dl.URL {
		t.Fatal("bucket not in the URL path")
	}
	if resp, body := e.fetch("GET", swapped, nil); resp.StatusCode == 200 || strings.Contains(string(body), "b-only") {
		t.Fatalf("A's URL read B: %d", resp.StatusCode)
	}
	// each crate lists only its own objects
	if l := e.ok(b, in{Op: contracts.CrateOpList}); len(l.Entries) != 1 || l.Entries[0].Size != 6 {
		t.Fatalf("B: %+v", l.Entries)
	}
}

func TestNotifyAndMetadataOnly(t *testing.T) {
	e := newEnv(t)
	c := e.crate("notify", 100)
	conn, err := pgx.ConnectConfig(context.Background(), e.pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), "LISTEN crate_results"); err != nil {
		t.Fatal(err)
	}
	r := e.submit(c, in{Op: contracts.CrateOpUpload, Key: "n/secret-looking-name.txt", Size: 3}, e.dev)
	e.run(r)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, err := conn.WaitForNotification(ctx)
	if err != nil || n.Payload != r.id.String() {
		t.Fatalf("notify: %v %+v", err, n)
	}
	// a refusal notifies too
	r2 := e.submit(c, in{Op: contracts.CrateOpList}, e.viewer)
	e.run(r2)
	n, err = conn.WaitForNotification(ctx)
	if err != nil || n.Payload != r2.id.String() {
		t.Fatalf("notify on refusal: %v %+v", err, n)
	}
	// the row has counts and codes only
	row := e.row(r.id)
	if row.Status != "done" || row.SealedInput != nil || !row.Ms.Valid || row.FinishedAt == nil {
		t.Fatalf("row: %+v", row)
	}
	// the result opens with the request's key and nothing else
	if _, ok := e.result(r); !ok {
		t.Fatal("result not readable")
	}
	r3 := e.submit(c, in{Op: contracts.CrateOpList}, e.dev)
	other := e.submit(c, in{Op: contracts.CrateOpList}, e.dev)
	e.run(r3)
	wrong := r3
	wrong.prv, wrong.pub = other.prv, other.pub
	if _, ok := e.result(wrong); ok {
		t.Fatal("another request's key opened the result")
	}
	log := e.logs.String()
	for _, bad := range []string{"secret-looking-name", "X-Amz-Signature", "X-Amz-Credential"} {
		if strings.Contains(log, bad) {
			t.Fatalf("%q reached the log:\n%s", bad, log)
		}
	}
	e.noSecretsInLogs()
}

func TestCancelledBeforeItRunsAndNotClaimedTwice(t *testing.T) {
	e := newEnv(t)
	c := e.crate("claims", 100)
	r := e.submit(c, in{Op: contracts.CrateOpList}, e.dev)
	e.run(r)
	// a second delivery of the same job does nothing
	e.run(r)
	if row := e.row(r.id); row.Status != "done" {
		t.Fatalf("%+v", row)
	}
	// a request left running by a crash is failed, never rerun
	r2 := e.submit(c, in{Op: contracts.CrateOpMkdir, Key: "once"}, e.dev)
	if _, err := e.pool.Exec(context.Background(), `UPDATE crate_requests SET status='running' WHERE id=$1`, r2.id); err != nil {
		t.Fatal(err)
	}
	e.run(r2)
	if row := e.row(r2.id); row.Status != "failed" || row.ErrorCode.String != contracts.CrateErrInterrupted {
		t.Fatalf("%+v", row)
	}
	if l := e.ok(c, in{Op: contracts.CrateOpList}); len(l.Folders) != 0 {
		t.Fatal("the interrupted write ran")
	}
}

func TestNotReadyCrate(t *testing.T) {
	e := newEnv(t)
	c := e.crate("later", 100)
	if _, err := e.pool.Exec(context.Background(), `UPDATE buckets SET status='deleting' WHERE id=$1`, c.ID); err != nil {
		t.Fatal(err)
	}
	e.refusedWith(c, in{Op: contracts.CrateOpList}, e.dev, "refused", contracts.CrateErrNotReady)
	if _, err := e.pool.Exec(context.Background(), `UPDATE buckets SET status='ready' WHERE id=$1`, c.ID); err != nil {
		t.Fatal(err)
	}
}

func mustQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}
