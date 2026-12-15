package assets

import _ "embed"

//go:embed bootstrap_comfy.py
var BootstrapComfyPy string

//go:embed build_drive_assets.py
var BuildDriveAssetsPy string

//go:embed pull_models.py
var PullModelsPy string
