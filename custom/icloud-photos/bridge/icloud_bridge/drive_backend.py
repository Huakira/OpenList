"""iCloud Drive backend built on pyicloud's ``api.drive`` (DriveService).

All Apple Drive HTTP calls live here. Items are addressed by their ``drivewsid``
(the directory-listing identifier); the virtual id ``"root"`` always names the
configured mount root folder (``root_path``, ``"/"`` by default). The bridge
keeps an in-memory map of the nodes seen in listings so download, rename, move
and delete can resolve a node (its ``docwsid``/``zone``/``etag``) without
re-walking the whole tree.
"""

from __future__ import annotations

import io
import logging
import os
import threading
from pathlib import Path
from typing import Any
from urllib.parse import quote

import requests

from .backend import BackendError

log = logging.getLogger("icloud_drive_bridge")

VIRTUAL_ROOT_ID = "root"


class DriveOpError(Exception):
    """A Drive operation failed with a specific HTTP status for OpenList."""

    def __init__(self, message: str, status: int = 400) -> None:
        super().__init__(message)
        self.status = status


def _iso_z(dt) -> str:
    if dt is None:
        return ""
    return dt.strftime("%Y-%m-%dT%H:%M:%S") + "Z"


class _NamedStream:
    """Give pyicloud's send_file() a clean filename while streaming tmp_path."""

    def __init__(self, raw, name: str) -> None:
        self._raw = raw
        self.name = name

    def read(self, n: int = -1) -> bytes:
        return self._raw.read(n)

    def seek(self, offset: int, whence: int = os.SEEK_SET) -> int:
        return self._raw.seek(offset, whence)

    def tell(self) -> int:
        return self._raw.tell()


def entry_from_node(node, parent_id: str = "") -> dict[str, Any]:
    from pyicloud.services.drive import DriveNode  # noqa: F401 - type anchor

    node_type = node.type
    is_dir = node_type != "file"
    size = 0
    if not is_dir:
        try:
            size = int(node.data.get("size") or 0)
        except (TypeError, ValueError):
            size = 0
    modified = node.date_modified or node.date_changed
    return {
        "id": node.data.get("drivewsid") or node.data.get("docwsid") or "",
        "name": node.name,
        "is_dir": is_dir,
        "size": size,
        "modified": _iso_z(modified),
        "created": _iso_z(node.date_changed),
        "parent_id": parent_id,
    }


class PyiCloudDriveBackend:
    """Live pyicloud-backed Drive client (serialised with one lock)."""

    def __init__(self, apple_id: str, cookie_dir: Path, china: bool = False, root_path: str = "/") -> None:
        from pyicloud import PyiCloudService
        from pyicloud.exceptions import PyiCloudException

        self.apple_id = apple_id.strip()
        self.root_path = (root_path or "/").strip() or "/"
        if not self.root_path.startswith("/"):
            self.root_path = "/" + self.root_path
        self._lock = threading.RLock()
        cookie_dir.mkdir(parents=True, exist_ok=True)
        try:
            # No password: reuse the session saved by the login step (like icloud_photos).
            self._api = PyiCloudService(
                self.apple_id,
                cookie_directory=str(cookie_dir),
                china_mainland=china,
            )
            if self._api.requires_2fa or self._api.requires_2sa:
                raise BackendError("no iCloud session yet: sign in with Apple ID, password and 2FA code")
            self._drive = self._api.drive
        except BackendError:
            raise
        except PyiCloudException as e:
            raise BackendError(f"iCloud session unavailable: {e}") from e
        except Exception as e:
            raise BackendError(f"iCloud session init failed: {type(e).__name__}: {e}") from e

        self._by_id: dict[str, Any] = {}
        self._parents: dict[str, str] = {}
        self._mount_node = None
        with self._lock:
            self._resolve_mount_root()

    def health(self) -> dict[str, Any]:
        return {"session": "ok", "root_path": self.root_path}

    def _resolve_mount_root(self):
        root = self._drive.root
        self._drive.refresh_root()
        root = self._drive.root
        rel = self.root_path.strip("/")
        node = root
        parent_id = VIRTUAL_ROOT_ID
        if rel:
            for part in rel.split("/"):
                found = None
                for child in node.get_children(force=True):
                    self._index(child, self._key_of(node))
                    if child.name == part and child.type != "file":
                        found = child
                if found is None:
                    raise DriveOpError(f"Root folder not found in iCloud Drive: {self.root_path}", 404)
                node = found
            # The configured mount folder itself is exposed as virtual "root".
        self._mount_node = node
        real_root_id = self._key_of(node)
        self._by_id[VIRTUAL_ROOT_ID] = node
        self._parents[VIRTUAL_ROOT_ID] = parent_id
        if real_root_id and real_root_id != VIRTUAL_ROOT_ID:
            # Also allow referencing the mount folder by its real drivewsid.
            self._by_id.setdefault(real_root_id, node)
        return node

    @staticmethod
    def _key_of(node) -> str:
        if node is None:
            return ""
        return node.data.get("drivewsid") or ""

    def _index(self, node, parent_id: str) -> None:
        key = self._key_of(node)
        if key:
            self._by_id[key] = node
            self._parents[key] = parent_id
        if key == self._key_of(getattr(self, "_mount_node", None)):
            self._by_id[VIRTUAL_ROOT_ID] = node

    def _folder_for(self, dir_id: str):
        if not dir_id or dir_id == VIRTUAL_ROOT_ID:
            node = self._mount_node or self._resolve_mount_root()
        else:
            node = self._by_id.get(dir_id)
            if node is None:
                raise DriveOpError("folder not in cache; refresh the directory listing first", 404)
        if node.type == "file":
            raise DriveOpError("not a directory", 400)
        return node

    def list(self, dir_id: str) -> list[dict[str, Any]]:
        with self._lock:
            try:
                folder = self._folder_for(dir_id)
                key = VIRTUAL_ROOT_ID if (not dir_id or dir_id == VIRTUAL_ROOT_ID) else self._key_of(folder)
                children = folder.get_children(force=True)
                out = []
                for child in children:
                    self._index(child, key)
                    out.append(entry_from_node(child, key))
                return out
            except DriveOpError:
                raise
            except BackendError:
                raise
            except Exception as e:
                raise self._map_exc(e, "list failed") from e

    def _get_node(self, item_id: str):
        if item_id == VIRTUAL_ROOT_ID:
            return self._folder_for(VIRTUAL_ROOT_ID)
        node = self._by_id.get(item_id)
        if node is None:
            raise DriveOpError("item not in cache; refresh the directory listing first", 404)
        return node

    def _refresh_folder(self, dir_id: str) -> None:
        try:
            self.list(dir_id)
        except Exception:
            log.warning("refreshing folder %s after write failed", dir_id, exc_info=True)

    def _refresh_parent_of(self, item_id: str) -> str:
        parent = self._parents.get(item_id, VIRTUAL_ROOT_ID)
        self._refresh_folder(parent)
        return parent

    def _map_exc(self, e: Exception, prefix: str) -> DriveOpError:
        from pyicloud.exceptions import PyiCloudAPIResponseException, TokenException

        if isinstance(e, TokenException):
            return DriveOpError(f"iCloud session token error ({prefix}): {e}", 401)
        if isinstance(e, PyiCloudAPIResponseException):
            code = getattr(e, "code", None)
            status = 502
            if code in (400, 404):
                status = 404 if code == 404 else 400
            elif code in (409,):
                status = 409
            elif code in (403, 423):
                status = 403
            return DriveOpError(f"{prefix}: iCloud returned {code or 'API error'} ({e})", status)
        return DriveOpError(f"{prefix}: {type(e).__name__}: {e}", 502)

    def mkdir(self, parent_id: str, name: str) -> dict[str, Any]:
        with self._lock:
            try:
                parent = self._folder_for(parent_id)
                self._drive.create_folders(parent.data["drivewsid"], name)
                key = VIRTUAL_ROOT_ID if (not parent_id or parent_id == VIRTUAL_ROOT_ID) else self._key_of(parent)
                for child in parent.get_children(force=True):
                    self._index(child, key)
                    if child.name == name and child.type != "file":
                        return entry_from_node(child, key)
                raise DriveOpError("folder was created but not returned by iCloud yet", 502)
            except DriveOpError:
                raise
            except Exception as e:
                raise self._map_exc(e, "create folder failed") from e

    def rename(self, item_id: str, name: str) -> dict[str, Any]:
        with self._lock:
            try:
                node = self._get_node(item_id)
                parent = self._parents.get(item_id, VIRTUAL_ROOT_ID)
                self._drive.rename_items(node.data["drivewsid"], node.data["etag"], name)
                parent_node = self._folder_for(parent)
                for child in parent_node.get_children(force=True):
                    self._index(child, parent)
                    if child.name == name or child.data.get("drivewsid") == item_id:
                        if child.data.get("drivewsid") == item_id or child.name == name:
                            return entry_from_node(child, parent)
                raise DriveOpError("renamed item not found in folder listing", 502)
            except DriveOpError:
                raise
            except Exception as e:
                raise self._map_exc(e, "rename failed") from e

    def move(self, item_id: str, to_parent_id: str) -> None:
        with self._lock:
            try:
                node = self._get_node(item_id)
                dst = self._folder_for(to_parent_id)
                old_parent = self._parents.get(item_id, VIRTUAL_ROOT_ID)
                self._drive.move_nodes_to_node([node], dst)
                self._refresh_folder(old_parent)
                self._refresh_folder(to_parent_id)
            except DriveOpError:
                raise
            except Exception as e:
                raise self._map_exc(e, "move failed") from e

    def copy(self, item_id: str, to_parent_id: str) -> None:
        with self._lock:
            try:
                from pyicloud.services.drive import DriveService

                node = self._get_node(item_id)
                dst = self._folder_for(to_parent_id)
                drive = self._drive
                payload = {
                    "destinationDrivewsId": dst.data["drivewsid"],
                    "items": [
                        {
                            "drivewsid": node.data["drivewsid"],
                            "etag": node.data["etag"],
                            "clientId": node.data["drivewsid"],
                        }
                    ],
                }
                resp = drive.session.post(
                    drive.service_root + "/copyItems",
                    params=drive.params,
                    json=payload,
                )
                DriveService._raise_if_error(resp)
                self._refresh_folder(to_parent_id)
            except DriveOpError:
                raise
            except Exception as e:
                raise self._map_exc(e, "copy failed") from e

    def remove(self, item_id: str) -> None:
        with self._lock:
            try:
                node = self._get_node(item_id)
                parent = self._parents.get(item_id, VIRTUAL_ROOT_ID)
                self._drive.move_items_to_trash(node.data["drivewsid"], node.data["etag"])
                self._by_id.pop(item_id, None)
                self._parents.pop(item_id, None)
                self._refresh_folder(parent)
            except DriveOpError:
                raise
            except Exception as e:
                raise self._map_exc(e, "remove failed") from e

    def upload(self, parent_id: str, name: str, src_path: str) -> dict[str, Any]:
        with self._lock:
            try:
                parent = self._folder_for(parent_id)
                with open(src_path, "rb") as raw:
                    parent.upload(_NamedStream(raw, name))
                key = VIRTUAL_ROOT_ID if (not parent_id or parent_id == VIRTUAL_ROOT_ID) else self._key_of(parent)
                children = parent.get_children(force=True)
                best = None
                for child in children:
                    self._index(child, key)
                    if child.name == name and child.type == "file":
                        if best is None or (child.date_modified and best.date_modified and child.date_modified > best.date_modified):
                            best = child
                if best is None:
                    raise DriveOpError("uploaded file not found in folder listing", 502)
                return entry_from_node(best, key)
            except DriveOpError:
                raise
            except Exception as e:
                raise self._map_exc(e, "upload failed") from e

    def open_raw(self, item_id: str, range_header: str | None = None):
        with self._lock:
            try:
                node = self._get_node(item_id)
                if node.type != "file":
                    raise DriveOpError("cannot download a folder", 400)
                size = int(node.data.get("size") or 0)
                if size == 0:
                    resp = requests.Response()
                    resp.status_code = 200
                    resp.raw = io.BytesIO(b"")
                    resp.headers["Content-Length"] = "0"
                    return resp
                drive = self._drive
                zone = node.data.get("zone") or "com.apple.CloudDocs"
                owner = node.owner_record_name
                path = f"/ws/{zone}/download/by_id"
                if owner:
                    path += "/" + quote(owner, safe="")
                params = dict(drive.params)
                params["document_id"] = node.data["docwsid"]
                meta = drive.session.get(drive._document_root + path, params=params, allow_redirects=True)
                from pyicloud.services.drive import DriveService

                DriveService._raise_if_error(meta)
                body = meta.json()
                token_info = body.get("data_token") or body.get("package_token") or {}
                url = token_info.get("url")
                if not url:
                    raise DriveOpError("iCloud did not return a download URL", 502)
                hdr = {}
                if range_header:
                    hdr["Range"] = range_header
                # Presigned URL: fetch without iCloud API params so signatures stay valid.
                dl = drive.session.get(url, stream=True, headers=hdr, allow_redirects=True)
                if dl.status_code == 410:
                    dl.close()
                    meta = drive.session.get(drive._document_root + path, params=params, allow_redirects=True)
                    DriveService._raise_if_error(meta)
                    token_info = meta.json().get("data_token") or meta.json().get("package_token") or {}
                    dl = drive.session.get(token_info["url"], stream=True, headers=hdr, allow_redirects=True)
                return dl
            except DriveOpError:
                raise
            except Exception as e:
                raise self._map_exc(e, "download failed") from e
