# custom/ — the OpenList build used on rbx

Upstream OpenList `v4.2.9` plus native iCloud Photos, embedded iCloud Drive,
PixCake, Immich and fnOS photo drivers. The only upstream code change is the
driver import block in `drivers/all.go`.

## What is in the image

| piece | where |
|---|---|
| OpenList binary | upstream `v4.2.9`, `CGO_ENABLED=0`, version stamped `v4.2.9+custom` |
| `drivers/icloud_photos` | native Go iCloud Photos driver; no Python sidecar |
| `drivers/icloud_drive` | Go driver with embedded Python bridge (`bridgefs/`) |
| `drivers/pixcake` | PixCake cloud projects |
| `drivers/immich`, `drivers/fnos_photo` | Immich and fnOS photo drivers |
| frontend | upstream prebuilt dist + our labels/tips (`patch-frontend.py`) |
| python3 + pyicloud + fastapi + uvicorn + pysocks | required by iCloud Drive only |

The frontend patch exists because the admin panel does not read a driver's Go
`help` tag: it looks field labels and tips up in its language pack
(`drivers.<driver>.<field>[-tips]`, `drivers.config.<driver>.alert`,
`drivers.drivers.<driver>`). `patch-frontend.py` writes our entries into the
`en` and `zh-CN` chunks; other languages fall back to English.

## Build

```bash
custom/build.sh        # test + compile (+ docker build)
custom/build.sh test   # only go test
```

- iCloud Photos is native Go. The Python source at
  `custom/icloud-photos/bridge` is copied only into
  `drivers/icloud_drive/bridgefs/`; `BRIDGE_SRC` overrides the source directory.
- The binary is a static cross-build. Build it on par, then copy `.out/openlist`,
  `custom/Dockerfile` and `custom/requirements.txt` to rbx for `docker build`.
- `public/dist` is fetched from the OpenList-Frontend release matching the tag
  and patched in place; delete it before changing `OPENLIST_VERSION`.

## iCloud Photos

The native driver keeps session, index, thumbnails and upload staging under the
storage data directory:

```text
session/       trusted session and cookies
index.sqlite3  local photo/album index
thumbs/        cached thumbnails
staging/       uploads waiting for iCloud
```

Sign-in happens from the storage form in two saves: Apple ID + password, then
the 6-digit code Apple sends. Existing `pyicloud` `.session` / `.cookiejar`
files from the old Photos bridge are migrated automatically on first start, so
an active bridge session is reused without re-entering credentials.

### Write switches

| field | default | effect |
|---|---|---|
| Allow changes to existing albums (`write_existing`) | off | Only albums and photos created through this storage can be changed. |
| Read only (`read_only`) | off | Refuse every write: upload, delete, rename, move, copy. |

Live Photos are always read-only. Delete moves a photo into the archive album
instead of removing it from iCloud.

## iCloud Drive

iCloud Drive still uses the embedded Python bridge. `Init` extracts it to
`<data_dir>/bridge`, starts `python3 -m icloud_bridge serve` on a loopback port,
and waits for `/v1/health`. One process is kept per data directory across
`Init` calls and killed when OpenList exits. Sign-in and session persistence use
the same two-save form flow as before.

## PixCake storage

Fill **either** `Token (JWT)` **or** `Token V2` + `Hardware UUID`.

**Getting the JWT** (needs the PixCake macOS client signed in on that Mac):

1. Read the encrypted `tokenV2` from the client's local SQLite database.
2. Get the Mac hardware UUID; the driver derives the AES key from it.
3. Paste both into `Token V2` and `Hardware UUID`. If you already have the plain
   JWT, paste it into `Token (JWT)` and leave the other two empty.

The JWT expires; when listing starts failing with an auth error, repeat the
steps above and save the storage again. This is a reverse-engineered client API,
not an official one.

Other fields: `Show team projects` also lists team projects; `Mount a single
project` takes a project ID; `Read only` (default off) refuses create-project,
upload and delete. PixCake has no rename/move/copy API, so those are always
refused.

## Deploy / rollback on rbx

`/opt/openlist/docker-compose.yml` is upstream and never edited;
`/opt/openlist/docker-compose.override.yml` only sets the custom image.

```bash
cd /opt/openlist && docker compose up -d
```

Rollback: restore the previous image tag in the override and, if the database
schema changed, restore `/opt/openlist/data` from `/opt/backups/openlist-*`.
