package assets

import _ "embed"

//go:embed bootstrap_comfy.py
var BootstrapComfyPy string

//go:embed build_drive_assets.py
var BuildDriveAssetsPy string

//go:embed model_agent.py
var ModelAgentPy string
