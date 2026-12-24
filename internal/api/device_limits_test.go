package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"petalbook.app/core/client/localapi"
	"petalbook.app/core/engine/gitstore"
	"petalbook.app/server/internal/api"
	"petalbook.app/server/internal/assetbucket/s3fake"
	"petalbook.app/server/internal/spaces"
)

func sumOf(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }

func (d *device) put(data string) devAnswer {
	d.t.Helper()
	return d.send("PUT", "/api/app/blobs/"+sumOf(data), "application/octet-stream", strings.NewReader(data))
}

// stagedFiles are the files of everybody's staged bytes, by name.
func (a *acc) stagedFiles() map[string]os.FileInfo {
	out := map[string]os.FileInfo{}
	_ = filepath.WalkDir(filepath.Join(a.dir, "device-blobs"), func(p string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if fi, err := e.Info(); err == nil {
				out[p] = fi
			}
		}
		return nil
	})
	return out
}

// open sends the head of a request and the first bytes of its body, and leaves the rest.
func (d *device) open(method, path, kind string, size int, first string) net.Conn {
	d.t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(d.url, "http://"))
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(func() { conn.Close() })
	fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: notes.example.test\r\nAuthorization: Bearer %s\r\nContent-Type: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		method, path, d.tok, kind, size, first)
	return conn
}

func rest(t *testing.T, conn net.Conn) string {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
	b, err := io.ReadAll(conn)
	if err != nil {
		t.Errorf("%v after %.300s", err, b)
	}
	return string(b)
}

// Bytes that are not what their name says any more are not made a photo.
func TestStagedBytesAreCheckedWhenTheyAreUsed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		photo := obj{"path": "assets/x/y.jpg", "sha256": d.stage("photo")}
		for p := range a.stagedFiles() {
			if err := os.Truncate(p, 0); err != nil {
				t.Fatal(err)
			}
		}
		if r := d.apply(tm.sid, "chg-1", photo).want(t, 400, "blob_unknown"); r.body["path"] != "assets/x/y.jpg" {
			t.Errorf("%s", r.raw)
		}
		d.send("HEAD", "/api/app/blobs/"+sumOf("photo"), "", nil).want(t, 404, "")
		d.stage("photo")
		if r := d.apply(tm.sid, "chg-1", photo).want(t, 200, ""); r.file(t, 0)["blob"] != gitstore.BlobID([]byte("photo")) {
			t.Errorf("%s", r.raw)
		}
	})
}

// What a change has used makes room for what is sent next; what none has used does not.
func TestStagedBytesThatWereUsedMakeRoom(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		// As much as a person may have, but for the photo.
		of := sha256.Sum256([]byte(tm.editorID))
		big := filepath.Join(a.dir, "device-blobs", fmt.Sprintf("%x", of[:16]), strings.Repeat("0", 64))
		if err := os.MkdirAll(filepath.Dir(big), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(big, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(os.Truncate(big, 1<<30-5), os.Chtimes(big, a.clock.Now(), a.clock.Now())); err != nil {
			t.Fatal(err)
		}
		photo := obj{"path": "assets/x/y.jpg", "sha256": d.stage("photo")}
		d.put("next").want(t, 507, "staging_full")
		first := d.apply(tm.sid, "chg-1", photo).want(t, 200, "")
		// It is still there for a repeat.
		if again := d.apply(tm.sid, "chg-1", photo).want(t, 200, ""); string(again.raw) != string(first.raw) {
			t.Errorf("%s", again.raw)
		}
		d.put("next").want(t, 200, "")
		d.send("HEAD", "/api/app/blobs/"+sumOf("photo"), "", nil).want(t, 404, "")
		d.send("HEAD", "/api/app/blobs/"+sumOf("next"), "", nil).want(t, 200, "")
		d.put("too much").want(t, 507, "staging_full")
	})
}

// A change is the same one when the space keeps its attachments elsewhere since.
func TestAChangeSentAgainAfterTheAttachmentsMoved(t *testing.T) {
	t.Parallel()
	eachAccounts(t, storageOpts(&netSwitch{}, nil), func(t *testing.T, a *acc) {
		admin := a.setup("kazuha", pw)
		remote, arem := filterRemote(t), filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", obj{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		d := newDevice(t, a, admin, "write", sid)
		at := "assets/AAAAAAAAA1/photo.jpg"
		files := []obj{newFile("AAAAAAAAA1", "A.md", "![](/"+at+")"), {"path": at, "sha256": d.stage("photo")}, newFile("AAAAAAAAA2", "B.md", "b")}
		first := d.apply(sid, "chg-1", files...).want(t, 200, "")
		tree := "assets/AAAAAAAAA1/Tree.jpg"
		move := obj{"path": tree, "base": obj{"commit": first.body["commit"], "path": at, "blob": gitstore.BlobID([]byte("photo"))}}
		second := d.apply(sid, "chg-2", move, newFile("AAAAAAAAA4", "D.md", "d")).want(t, 200, "")
		admin.do("PUT", spacePath(sid)+"/remote/assets", connectBody("file://"+arem)).want(t, 200, "")
		// The photo went to the other place since, which is all that is answered otherwise.
		again := d.apply(sid, "chg-1", files...).want(t, 200, "")
		if again.body["commit"] != first.body["commit"] || again.body["written"] != first.body["written"] || fmt.Sprint(again.file(t, 0), again.file(t, 2)) != fmt.Sprint(first.file(t, 0), first.file(t, 2)) {
			t.Errorf("\n%s\n%s", first.raw, again.raw)
		}
		if again := d.apply(sid, "chg-2", move, newFile("AAAAAAAAA4", "D.md", "d")).want(t, 200, ""); fmt.Sprint(again.body["commit"], again.body["files"]) != fmt.Sprint(second.body["commit"], second.body["files"]) {
			t.Errorf("\n%s\n%s", second.raw, again.raw)
		}
		d.apply(sid, "chg-1", newFile("AAAAAAAAA3", "C.md", "c")).want(t, 409, "conflict")
	})
}

// Who is suspended, and everybody of an organisation that is disabled, is told so and
// not that the space is gone, for which a device would give up its copy. Others learn
// nothing.
func TestADeviceOfSomebodySuspended(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		f := newTenFx(t, a)
		a.flush(f.spaceB)
		tip := a.tip(f.spaceB)
		own := f.memB.do("POST", "/api/spaces", obj{"name": "Mine"}).want(t, 201, "").body["id"].(string)
		gone := f.admB.do("POST", "/api/spaces", obj{"name": "Left"}).want(t, 201, "").body["id"].(string)
		f.admB.do("POST", spacePath(gone)+"/members", obj{"username": "mem-b", "role": "editor"}).want(t, 201, "")
		_, secret := mkToken(t, f.memB, "write", nil, f.spaceB, own, gone)
		d := &device{t: t, a: a, url: a.listen(), tok: secret}
		f.admB.do("DELETE", spacePath(gone)+"/members/"+f.userB, nil).want(t, 204, "")
		stranger := newDevice(t, a, f.memA, "write", f.spaceA)
		ask := func(d *device, sid string, code int, word string) {
			t.Helper()
			d.send("GET", "/api/app/spaces/"+sid+"/changes", "", nil).want(t, code, word)
			d.apply(sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a")).want(t, code, word)
		}
		member, tenant := "/api/admin/tenants/"+f.tenB+"/members/"+f.userB, "/api/admin/tenants/"+f.tenB
		for _, x := range []struct {
			path    string
			off, on obj
		}{{member, obj{"state": "suspended"}, obj{"state": "active"}}, {tenant, obj{"disabled": true}, obj{"disabled": false}}} {
			f.root.do("PATCH", x.path, x.off).want(t, 200, "")
			ask(d, f.spaceB, 403, "space_disabled")
			ask(d, own, 403, "space_disabled")
			ask(d, gone, 404, "not_found")
			ask(d, f.spaceA, 404, "not_found")
			ask(stranger, f.spaceB, 404, "not_found")
			f.root.do("PATCH", x.path, x.on).want(t, 200, "")
			d.changes(f.spaceB, "")
		}
		f.root.do("PATCH", tenant, obj{"disabled": true}).want(t, 200, "")
		d.put("photo").want(t, 403, "space_disabled")
		f.root.do("PATCH", tenant, obj{"disabled": false}).want(t, 200, "")
		// A deleted space is gone for a suspended person too.
		f.root.do("PATCH", member, obj{"state": "suspended"}).want(t, 200, "")
		f.root.do("DELETE", "/api/admin/spaces/"+own, obj{"reason": "tidy up"}).want(t, 200, "")
		ask(d, own, 404, "not_found")
		f.root.do("PATCH", member, obj{"state": "active"}).want(t, 200, "")
		if a.tip(f.spaceB) != tip {
			t.Error("the space was changed")
		}
	})
}

// Attachments kept apart that moved are copied once each, and not before there is room.
func TestADeviceMovesAttachmentsKeptApart(t *testing.T) {
	t.Parallel()
	o, disk := bucketOpts(), pressureOpts()
	bucket := o.spaces
	o.spaces = func(o *spaces.Options) { bucket(o); disk.spaces(o) }
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		fake := s3fake.New()
		defer fake.Close()
		admin := a.setup("kazuha", pw)
		admin.do("PUT", bucketPath, bucketBody(fake)).want(t, 200, "")
		admin.putSetting("storage.assets", "bucket").want(t, 200, "")
		remote := filterRemote(t)
		pushVersions(t, remote, 1)
		sid := admin.do("POST", "/api/spaces", obj{"name": "Followed", "remote": connectBody("file://" + remote)}).want(t, 201, "").body["id"].(string)
		d := newDevice(t, a, admin, "write", sid)
		data := strings.Repeat("photo", 2000)
		at := "assets/AAAAAAAAA1/photo.jpg"
		r := d.apply(sid, "chg-1", newFile("AAAAAAAAA1", "A.md", "a"), obj{"path": at, "sha256": d.stage(data)}).want(t, 200, "")
		base := obj{"commit": r.body["commit"], "path": at, "blob": gitstore.BlobID([]byte(data))}
		to := func(name string) obj { return obj{"path": "assets/AAAAAAAAA1/" + name, "base": base} }
		if r := d.apply(sid, "chg-2", to("a.jpg"), to("b.jpg")).want(t, 400, "invalid"); r.body["path"] != "assets/AAAAAAAAA1/b.jpg" {
			t.Errorf("%s", r.raw)
		}
		had, stored := len(a.stagedFiles()), len(fake.Keys())
		admin.putSetting("storage.siteBudget", pressureGiB).want(t, 200, "")
		fill(t, a, sid, pressureGiB*97/100)
		d.apply(sid, "chg-3", to("a.jpg")).want(t, 503, "temporarily_unavailable")
		if n := len(fake.Keys()); n != stored {
			t.Errorf("stored: %v", fake.Keys())
		}
		fill(t, a, sid, pressureGiB/2)
		d.apply(sid, "chg-3", to("a.jpg")).want(t, 200, "")
		if n := len(fake.Keys()); n != stored+1 {
			t.Errorf("stored: %v", fake.Keys())
		}
		if n := len(a.stagedFiles()); n != had {
			t.Errorf("%d files are left, %d before", n, had)
		}
	})
}

// An upload whose line was lost gives its place back soon.
func TestADeviceWhoseUploadsStop(t *testing.T) {
	t.Parallel()
	o := accOpts{api: func(o *api.Options) { o.BodyTimes = localapi.BodyTimes{Idle: 2 * time.Second} }}
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		var open []net.Conn
		for range 4 {
			open = append(open, d.open("PUT", "/api/app/blobs/"+sumOf("photo"), "application/octet-stream", 5, "pho"))
		}
		for _, c := range open {
			if r := rest(t, c); !strings.HasPrefix(r, "HTTP/1.1 408") {
				t.Errorf("%.300s", r)
			}
		}
		d.put("photo").want(t, 200, "")
	})
}

// While a change arrives its space is not held, and who may write it is asked again
// when it is here.
func TestADeviceLosesItsAccessWhileItSends(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		tm := newTeam(t, a)
		a.flush(tm.sid)
		tip := a.tip(tm.sid)
		body, err := json.Marshal(obj{"form": 1, "change": "chg-1", "files": []obj{newFile("AAAAAAAAA1", "A.md", "a")}})
		if err != nil {
			t.Fatal(err)
		}
		member := spacePath(tm.sid) + "/members/" + tm.editorID
		id, secret := mkToken(t, tm.editor, "write", nil, tm.sid)
		d := &device{t: t, a: a, url: a.listen(), tok: secret}
		for _, x := range []struct {
			want string
			lose func()
		}{
			{"404", func() { tm.owner.do("DELETE", member, nil).want(t, 204, "") }},
			{"403", func() { tm.owner.do("PATCH", member, obj{"role": "viewer"}).want(t, 200, "") }},
			{"401", func() { tm.editor.do("DELETE", "/api/account/tokens/"+id, nil).want(t, 204, "") }},
		} {
			switch x.want { // it has to be let in at first
			case "403":
				tm.owner.do("POST", spacePath(tm.sid)+"/members", obj{"username": "edith", "role": "editor"}).want(t, 201, "")
			case "401":
				tm.owner.do("PATCH", member, obj{"role": "editor"}).want(t, 200, "")
			}
			a.clock.Advance(time.Minute)
			c := d.open("POST", "/api/app/spaces/"+tm.sid+"/apply", "application/json", len(body), string(body[:10]))
			time.Sleep(700 * time.Millisecond) // it is let in, and waits for the rest
			x.lose()
			c.Write(body[10:])
			if r := rest(t, c); !strings.HasPrefix(r, "HTTP/1.1 "+x.want) {
				t.Errorf("want %s: %.400s", x.want, r)
			}
			if a.tip(tm.sid) != tip {
				t.Error("it was written")
			}
		}
		o := newDevice(t, a, tm.owner, "write", tm.sid)
		c := o.open("POST", "/api/app/spaces/"+tm.sid+"/apply", "application/json", len(body), string(body[:10]))
		time.Sleep(700 * time.Millisecond)
		root.do("DELETE", "/api/admin/spaces/"+tm.sid, obj{"reason": "tidy up"}).want(t, 200, "")
		c.Write(body[10:])
		if r := rest(t, c); !strings.HasPrefix(r, "HTTP/1.1 404") {
			t.Errorf("a deleted space: %.400s", r)
		}
	})
}

// Changes that are announced and do not come keep nobody else from sending.
func TestChangesThatOnlyBeginTakeNoRoom(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		var o []*device
		for _, c := range []*client{tm.outsider, tm.viewer} {
			o = append(o, newDevice(t, a, c, "write", c.personalSpace()))
		}
		for i, c := range []*client{tm.outsider, tm.viewer} {
			for range 2 {
				o[i].open("POST", "/api/app/spaces/"+c.personalSpace()+"/apply", "application/json", 128<<20, "{")
			}
		}
		time.Sleep(700 * time.Millisecond)
		// A body that waits in a file for the most part, and no page, which takes long to index.
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		text := strings.Repeat("0123456789abcde\n", 9<<16)
		r := d.apply(tm.sid, "chg-1", obj{"path": "list.txt", "content": text}).want(t, 200, "")
		if want := gitstore.BlobID([]byte(text)); r.file(t, 0)["blob"] != want {
			t.Errorf("another text than was sent: %.300s", r.raw)
		}
		for p := range a.stagedFiles() {
			t.Errorf("%s was left", p)
		}
	})
}

// The time of the sweep and the lists in memory agree.
func TestTheSweepOfStagedBytesKeepsWhatIsUsed(t *testing.T) {
	t.Parallel()
	eachAccounts(t, accOpts{}, func(t *testing.T, a *acc) {
		tm := newTeam(t, a)
		d := newDevice(t, a, tm.editor, "write", tm.sid)
		photo := obj{"path": "assets/x/y.jpg", "sha256": d.stage("photo")}
		d.apply(tm.sid, "chg-1", photo).want(t, 200, "")
		a.clock.Advance(23 * time.Hour)
		if err := a.mgr.SweepStagedBlobs(context.Background()); err != nil || len(a.stagedFiles()) != 1 {
			t.Errorf("%v, %v", err, a.stagedFiles())
		}
		a.clock.Advance(2 * time.Hour)
		if err := a.mgr.SweepStagedBlobs(context.Background()); err != nil || len(a.stagedFiles()) != 0 {
			t.Errorf("%v, %v", err, a.stagedFiles())
		}
		d.stage("photo") // its folder is made again
		d.apply(tm.sid, "chg-2", obj{"path": "assets/x/z.jpg", "sha256": sumOf("photo")}).want(t, 200, "")
	})
}
