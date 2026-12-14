package main

import (
	"compute-pilot-plugins/internal/pluginhost"
	comfyuicolab "compute-pilot-plugins/plugins/comfyui-colab"
)

func main() {
	pluginhost.Run(comfyuicolab.PluginType, comfyuicolab.Factory)
}
