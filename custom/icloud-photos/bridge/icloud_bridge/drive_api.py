"""JSON + streaming API for iCloud Drive (used by OpenList's iCloudDrive driver).

Reuses the same two-save password + 2FA sign-in flow as the Photos bridge
(icloud_bridge.login.LoginState) and shares its session cookie directory layout,
but runs as its own process with its own data directory so it never races the
Photos bridge's cookie jar or index.
"""

from __future__ import annotations

import hmac
import logging
import uuid
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any

import requests
from fastapi import Depends, FastAPI, Header, HTTPException, Request
from fastapi.responses import JSONResponse, StreamingResponse
from pydantic import BaseModel
from starlette.background import BackgroundTask
from starlette.concurrency import run_in_threadpool

from . import config
from .backend import BackendError
from .drive_backend import DriveOpError, PyiCloudDriveBackend
from .login import LoginState

log = logging.getLogger("icloud_drive_bridge")


class LoginBody(BaseModel):
    apple_id: str
    password: str = ""
    code: str = ""


class MkdirBody(BaseModel):
    parent: str
    name: str


class RenameBody(BaseModel):
    id: str
    name: str


class MoveBody(BaseModel):
    id: str
    to: str


class RemoveBody(BaseModel):
    id: str


def make_drive_backend(s: config.Settings, root_folder: str) -> PyiCloudDriveBackend:
    return PyiCloudDriveBackend(s.apple_id, s.cookie_dir, china=s.china, root_path=root_folder)


def create_drive_app(
    settings: config.Settings | None = None,
    backend: Any | None = None,
    root_folder: str = "/",
) -> FastAPI:
    s = settings or config.load()
    s.data_dir.mkdir(parents=True, exist_ok=True)
    login_state = LoginState()
    state: dict[str, Any] = {"error": None, "root_folder": root_folder}

    def build_backend():
        if backend is not None:
            return backend
        if not s.apple_id:
            raise BackendError("no Apple ID configured yet")
        return make_drive_backend(s, state["root_folder"])

    @asynccontextmanager
    async def lifespan(app: FastAPI):
        try:
            app.state.drv = build_backend()
            state["error"] = None
        except Exception as e:
            app.state.drv = None
            state["error"] = f"{type(e).__name__}: {e}"
        yield

    app = FastAPI(title="icloud-drive-bridge", lifespan=lifespan)

    def auth(authorization: str = Header(default="")) -> None:
        if not hmac.compare_digest(authorization, f"Bearer {s.token}"):
            raise HTTPException(401, "bad token")

    def drv_of(request: Request):
        drv = request.app.state.drv
        if drv is None:
            raise HTTPException(503, detail=state["error"] or "iCloud session unavailable")
        return drv

    def ensure_writable() -> None:
        if s.read_only:
            raise DriveOpError("read-only mode is enabled for this storage", 423)

    @app.exception_handler(DriveOpError)
    async def drive_op_error(_: Request, e: DriveOpError):
        return JSONResponse({"error": str(e), "kind": "DriveOpError"}, status_code=e.status)

    @app.exception_handler(BackendError)
    async def backend_error(_: Request, e: BackendError):
        return JSONResponse({"error": str(e), "kind": "BackendError"}, status_code=502)

    guard = [Depends(auth)]

    @app.get("/v1/health")
    def health(request: Request):
        drv = request.app.state.drv
        body = {
            "ok": drv is not None and state["error"] is None,
            "error": state["error"],
            "read_only": s.read_only,
            "pending_login": login_state.pending_for(),
        }
        if drv is not None:
            try:
                body.update(drv.health())
            except Exception as e:
                body.update(ok=False, error=f"{type(e).__name__}: {e}")
        return JSONResponse(body, status_code=200 if body["ok"] else 503)

    @app.get("/v1/login", dependencies=guard)
    def login_status():
        return {"pending_login": login_state.pending_for(), "apple_id": s.apple_id}

    @app.post("/v1/login", dependencies=guard)
    def login(b: LoginBody):
        if b.code:
            login_state.submit(b.apple_id, b.code)
        elif not login_state.start(b.apple_id, b.password, s.cookie_dir, s.china):
            return {"ok": False, "needs_2fa": True, "apple_id": b.apple_id.strip()}
        try:
            # Persist the signed-in Apple ID on the frozen dataclass before building.
            object.__setattr__(s, "apple_id", b.apple_id.strip())
            app.state.drv = backend if backend is not None else make_drive_backend(s, state["root_folder"])
            state["error"] = None
        except Exception as e:
            app.state.drv = None
            state["error"] = f"{type(e).__name__}: {e}"
            raise HTTPException(500, detail=state["error"])
        return {"ok": True, "needs_2fa": False}

    @app.get("/v1/list", dependencies=guard)
    def list_(request: Request, id: str = "root"):
        items = drv_of(request).list(id)
        return {"items": items}

    @app.get("/v1/raw", dependencies=guard)
    def raw(request: Request, id: str):
        res = drv_of(request).open_raw(id, request.headers.get("range"))
        status = getattr(res, "status_code", 200)
        if status >= 400:
            res.close()
            raise HTTPException(status_code=502 if status >= 500 else status, detail=f"iCloud download returned {status}")
        keep = {
            k: v for k, v in res.headers.items()
            if k.lower() in ("content-type", "content-length", "content-range", "accept-ranges")
        }
        return StreamingResponse(
            res.iter_content(chunk_size=256 << 10),
            status_code=status,
            headers=keep,
            background=BackgroundTask(res.close),
        )

    @app.put("/v1/upload", dependencies=guard)
    async def upload(request: Request, parent: str, name: str):
        ensure_writable()
        staging_dir = Path(s.data_dir) / "staging"
        staging_dir.mkdir(parents=True, exist_ok=True)
        tmp_path = staging_dir / f"up-{uuid.uuid4().hex}"
        try:
            with open(tmp_path, "wb") as f:
                async for chunk in request.stream():
                    if chunk:
                        f.write(chunk)
            entry = await run_in_threadpool(drv_of(request).upload, parent, name, str(tmp_path))
            return entry
        finally:
            tmp_path.unlink(missing_ok=True)

    @app.post("/v1/mkdir", dependencies=guard)
    def mkdir(request: Request, b: MkdirBody):
        ensure_writable()
        return drv_of(request).mkdir(b.parent, b.name)

    @app.post("/v1/rename", dependencies=guard)
    def rename(request: Request, b: RenameBody):
        ensure_writable()
        return drv_of(request).rename(b.id, b.name)

    @app.post("/v1/move", dependencies=guard)
    def move(request: Request, b: MoveBody):
        ensure_writable()
        drv_of(request).move(b.id, b.to)
        return {"ok": True}

    @app.post("/v1/copy", dependencies=guard)
    def copy(request: Request, b: MoveBody):
        ensure_writable()
        drv_of(request).copy(b.id, b.to)
        return {"ok": True}

    @app.post("/v1/remove", dependencies=guard)
    def remove(request: Request, b: RemoveBody):
        ensure_writable()
        drv_of(request).remove(b.id)
        return {"ok": True}

    @app.post("/v1/refresh", dependencies=guard)
    def refresh(request: Request):
        drv = drv_of(request)
        drv.list("root")
        return {"ok": True}

    return app
