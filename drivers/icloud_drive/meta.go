package icloud_drive

import (
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type Addition struct {
	// Field labels, tips and the banner come from custom/i18n/ (patched into the
	// frontend by custom/patch-frontend.py); a non-empty help tag shows the tip.
	AppleID       string `json:"apple_id" type:"string" required:"true" help:"Apple ID of the account that owns the iCloud Drive."`
	Password      string `json:"password" type:"string" required:"false" help:"Apple ID password. Needed on first sign-in or when the 30-day trust token expires."`
	TwoFactorCode string `json:"two_factor_code" type:"string" required:"false" help:"Six-digit code Apple sends. Fill it in and save again when asked."`
	RootFolder    string `json:"root_folder" type:"string" default:"/" required:"false" help:"Sub-folder inside iCloud Drive to mount, e.g. /icloud. Default / mounts the whole iCloud Drive."`
	China         bool   `json:"china" type:"bool" default:"false" help:"The Apple ID's region is China mainland (icloud.com.cn)."`
	EgressProxy   string `json:"proxy" type:"string" required:"false" help:"Proxy for the iCloud connection, e.g. socks5h://host:1080. Empty keeps the container's proxy settings."`
	ReadOnly      bool   `json:"read_only" type:"bool" default:"false" help:"Refuse every write: upload, delete, rename, move, copy."`
	DataDir       string `json:"data_dir" type:"string" required:"false" help:"Where the bridge keeps its session and logs. Defaults to data/icloud-drive."`
}

var config = driver.Config{
	Name:        "iCloudDrive",
	LocalSort:   true,
	DefaultRoot: "root",
	CheckStatus: true,
	Alert:       "info|iCloud Drive via embedded pyicloud bridge. Sign-in takes two saves: Apple ID + password, then the 6-digit 2FA code. Delete moves items to the iCloud trash (recoverable on iCloud.com).",
	OnlyProxy:   true,
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &ICloudDrive{}
	})
}
