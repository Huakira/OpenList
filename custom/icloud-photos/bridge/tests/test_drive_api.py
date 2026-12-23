"""Unit tests for the iCloud Drive bridge API (no real Apple calls)."""

from __future__ import annotations

import io
import uuid
from pathlib import Path

import requests
from fastapi.testclient import TestClient

from icloud_bridge import config
from icloud_bridge.drive_api import create_drive_app
from icloud_bridge.drive_backend import DriveOpError, _NamedStream, entry_from_node


class FakeNode:
    def __init__(self, wsid, name, is_dir=False, size=0, data=None):
        self.data = {"drivewsid": wsid, "size": size}
        if data:
            self.data.update(data)
        self._name = name
        self._type = "folder" if is_dir else "file"

    @property
    def name(self):
        return self._name

    @property
    def type(self):
        return self._type

    @property
    def size(self):
        return self.data.get("size")

    @property
    def date_modified(self):
        return None

    @property
    def date_changed(self):
        return None


class MemoryDriveBackend:
    def __init__(self, root_path="/"):
        self.root_path = root_path
        self._items: dict[str, tuple[str, dict]] = {}
        self._blobs: dict[str, bytes] = {}
        self._seed()

    def _seed(self):
        self._items["root"] = ("", {"id": "root", "name": "root", "is_dir": True, "size": 0, "modified": "", "created": "", "parent_id": ""})
        self._add("root", "d1", "icloud", True)
        self._add("d1", "f1", "readme.txt", False, b"hello world")
        self._add("root", "d2", "Documents", True)

    def _add(self, parent, wsid, name, is_dir, content=b""):
        self._items[wsid] = (parent, {
            "id": wsid, "name": name, "is_dir": is_dir, "size": len(content),
            "modified": "2026-12-23T00:00:00Z", "created": "2026-12-23T00:00:00Z", "parent_id": parent,
        })
        self._blobs[wsid] = content

    def health(self):
        return {"session": "ok", "root_path": self.root_path}

    def _require_dir(self, dir_id):
        if dir_id not in self._items or not self._items[dir_id][1]["is_dir"]:
            raise DriveOpError(f"not a directory: {dir_id}", 404)

    def list(self, dir_id):
        self._require_dir(dir_id)
        return [e for p, e in self._items.values() if p == dir_id]

    def _get(self, item_id):
        if item_id not in self._items:
            raise DriveOpError("not found", 404)
        return self._items[item_id]

    def open_raw(self, item_id, range_header=None):
        _, e = self._get(item_id)
        if e["is_dir"]:
            raise DriveOpError("cannot download a folder", 400)
        blob = self._blobs[item_id]
        r = requests.Response()
        if range_header and range_header.startswith("bytes="):
            s, e_end = range_header[6:].split("-", 1)
            start = int(s)
            end = int(e_end) if e_end else len(blob) - 1
            end = min(end, len(blob) - 1)
            r._content = blob[start : end + 1]
            r.status_code = 206
            r.headers.update({
                "Content-Length": str(len(r._content)),
                "Content-Range": f"bytes {start}-{end}/{len(blob)}",
                "Content-Type": "application/octet-stream",
            })
            r.raw = io.BytesIO(r._content)
        else:
            r._content = blob
            r.raw = io.BytesIO(blob)
            r.status_code = 200
            r.headers.update({"Content-Length": str(len(blob)), "Content-Type": "application/octet-stream"})
        return r

    def mkdir(self, parent_id, name):
        self._require_dir(parent_id)
        for p, e in self._items.values():
            if p == parent_id and e["name"] == name:
                raise DriveOpError("already exists", 409)
        wsid = f"d-{uuid.uuid4().hex[:6]}"
        self._add(parent_id, wsid, name, True)
        return self._items[wsid][1]

    def rename(self, item_id, name):
        p, e = self._get(item_id)
        self._items[item_id] = (p, {**e, "name": name})
        return self._items[item_id][1]

    def move(self, item_id, to_parent_id):
        self._require_dir(to_parent_id)
        _, e = self._get(item_id)
        self._items[item_id] = (to_parent_id, {**e, "parent_id": to_parent_id})

    def copy(self, item_id, to_parent_id):
        self._require_dir(to_parent_id)
        _, e = self._get(item_id)
        wsid = f"copy-{uuid.uuid4().hex[:6]}"
        self._add(to_parent_id, wsid, e["name"], e["is_dir"], self._blobs.get(item_id, b""))

    def remove(self, item_id):
        self._get(item_id)
        to_del = [item_id]
        i = 0
        while i < len(to_del):
            cur = to_del[i]
            to_del.extend(k for k, (p, _) in self._items.items() if p == cur)
            i += 1
        for k in to_del:
            self._items.pop(k, None)
            self._blobs.pop(k, None)

    def upload(self, parent_id, name, src_path):
        self._require_dir(parent_id)
        data = Path(src_path).read_bytes()
        wsid = f"u-{uuid.uuid4().hex[:6]}"
        self._add(parent_id, wsid, name, False, data)
        return self._items[wsid][1]


def _settings(tmp_path: Path, read_only: bool = False) -> config.Settings:
    return config.Settings(
        token="test-token",
        data_dir=tmp_path,
        apple_id="user@example.com",
        read_only=read_only,
    )


def _client(tmp_path: Path, backend=None, read_only: bool = False, root_folder="/") -> TestClient:
    app = create_drive_app(_settings(tmp_path, read_only), backend=backend or MemoryDriveBackend(), root_folder=root_folder)
    c = TestClient(app)
    c.__enter__()
    return c


def test_auth_guard(tmp_path):
    c = TestClient(create_drive_app(_settings(tmp_path), backend=MemoryDriveBackend()))
    assert c.get("/v1/list").status_code == 401


def test_list_and_range_download(tmp_path):
    c = _client(tmp_path)
    h = {"Authorization": "Bearer test-token"}
    r = c.get("/v1/list", params={"id": "root"}, headers=h)
    assert r.status_code == 200
    assert {x["name"] for x in r.json()["items"]} == {"icloud", "Documents"}

    r = c.get("/v1/list", params={"id": "d1"}, headers=h)
    assert [x["id"] for x in r.json()["items"]] == ["f1"]

    r = c.get("/v1/raw", params={"id": "f1"}, headers={**h, "Range": "bytes=0-4"})
    assert r.status_code == 206
    assert r.content == b"hello"
    assert r.headers["content-range"] == "bytes 0-4/11"


def test_writes_and_staging_cleanup(tmp_path):
    c = _client(tmp_path)
    h = {"Authorization": "Bearer test-token"}
    mk = c.post("/v1/mkdir", json={"parent": "root", "name": "新建夹"}, headers=h)
    assert mk.status_code == 200
    sub_id = mk.json()["id"]

    up = c.put("/v1/upload", params={"parent": sub_id, "name": "note.txt"}, content=b"payload-body", headers=h)
    assert up.status_code == 200
    fid = up.json()["id"]
    assert list((tmp_path / "staging").iterdir()) == []

    rn = c.post("/v1/rename", json={"id": fid, "name": "note2.txt"}, headers=h)
    assert rn.status_code == 200 and rn.json()["name"] == "note2.txt"

    mv = c.post("/v1/move", json={"id": fid, "to": "d2"}, headers=h)
    assert mv.status_code == 200

    cp = c.post("/v1/copy", json={"id": "f1", "to": "d2"}, headers=h)
    assert cp.status_code == 200

    rm = c.post("/v1/remove", json={"id": "f1"}, headers=h)
    assert rm.status_code == 200
    assert all(x["id"] != "f1" for x in c.get("/v1/list", params={"id": "d1"}, headers=h).json()["items"])


def test_read_only_blocks_writes(tmp_path):
    c = _client(tmp_path, read_only=True)
    h = {"Authorization": "Bearer test-token"}
    assert c.post("/v1/mkdir", json={"parent": "root", "name": "x"}, headers=h).status_code == 423
    assert c.put("/v1/upload", params={"parent": "root", "name": "x.txt"}, content=b"x", headers=h).status_code == 423
    assert c.post("/v1/remove", json={"id": "f1"}, headers=h).status_code == 423
    assert c.get("/v1/list", params={"id": "root"}, headers=h).status_code == 200


def test_named_stream_and_entry():
    raw = io.BytesIO(b"1234567890")
    s = _NamedStream(raw, "报告.pdf")
    s.seek(0, 2)
    assert s.tell() == 10
    s.seek(0)
    assert s.read(3) == b"123"
    assert s.name == "报告.pdf"

    n = FakeNode("FOLDER::x::1", "testdir", is_dir=True)
    e = entry_from_node(n)
    assert e["id"] == "FOLDER::x::1" and e["is_dir"] and e["size"] == 0
