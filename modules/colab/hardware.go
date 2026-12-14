package colab

import (
	"fmt"
	"strings"
)

// HardwareSpec describes one Google Colab compute accelerator supported by `colab new`.
type HardwareSpec struct {
	ID              string  `json:"id"`
	DisplayName     string  `json:"display_name"`
	Kind            string  `json:"kind"` // "GPU" | "TPU" | "CPU"
	CLIFlag         string  `json:"cli_flag,omitempty"`
	CLIValue        string  `json:"cli_value,omitempty"`
	ArchName        string  `json:"arch_name"`
	Architecture    string  `json:"architecture"`
	ArchNote        string  `json:"arch_note"`
	PeakCompute     string  `json:"peak_compute"`
	PerfScore       int     `json:"perf_score"`  // 0-100 relative AI compute performance score
	PerfTier        string  `json:"perf_tier"`   // "S+ 旗舰" | "S 专用旗舰" | "A 强力" | "B 主力" | "C 入门" | "D 辅助"
	ValueScore      int     `json:"value_score"` // 0-100 cost-efficiency score relative to CU/hr
	ValueLabel      string  `json:"value_label"`
	VRAM            string  `json:"vram"`
	MemoryType      string  `json:"memory_type"`
	SystemRAMHint   string  `json:"system_ram_hint"`
	Precision       string  `json:"precision"`
	SupportsHighMem bool    `json:"supports_high_mem"`
	CUDACompatible  bool    `json:"cuda_compatible"`
	EstCUPerHour    float64 `json:"est_cu_per_hour"`
	TierHint        string  `json:"tier_hint"`
	Summary         string  `json:"summary"`
}

var catalog = []HardwareSpec{
	{
		ID:              "L4",
		DisplayName:     "NVIDIA L4",
		Kind:            "GPU",
		CLIFlag:         "--gpu",
		CLIValue:        "L4",
		ArchName:        "Ada Lovelace 架构",
		Architecture:    "NVIDIA Ada Lovelace (sm_89 · 4nm · 7,424 CUDA 核)",
		ArchNote:        "第 4 代 Tensor Core，原生支持 BF16 / FP8 与新一代媒体编解码，能效比极高。",
		PeakCompute:     "~121 TFLOPS (BF16/FP16) · ~242 TFLOPS (FP8)",
		PerfScore:       58,
		PerfTier:        "B 主力",
		ValueScore:      95,
		ValueLabel:      "性价比之王",
		VRAM:            "24 GB",
		MemoryType:      "GDDR6 (300 GB/s)",
		SystemRAMHint:   "约 53 GB（固定高内存形态）",
		Precision:       "FP16 / BF16 / FP8 / TF32",
		SupportsHighMem: false,
		CUDACompatible:  true,
		EstCUPerHour:    2.73,
		TierHint:        "Pro / PAYG / Pro+",
		Summary:         "SDXL 与 Flux 日常主力卡，24GB 显存且原生支持 BF16/FP8，综合性价比最高。",
	},
	{
		ID:              "T4",
		DisplayName:     "NVIDIA Tesla T4",
		Kind:            "GPU",
		CLIFlag:         "--gpu",
		CLIValue:        "T4",
		ArchName:        "Turing 架构",
		Architecture:    "NVIDIA Turing (sm_75 · 12nm · 2,560 CUDA 核)",
		ArchNote:        "第 2 代 Tensor Core 老架构，支持 FP16 / INT8 但无原生 BF16，跑 Flux 较慢。",
		PeakCompute:     "~65 TFLOPS (FP16) · 260 TOPS (INT8)",
		PerfScore:       34,
		PerfTier:        "C 入门",
		ValueScore:      86,
		ValueLabel:      "省钱入门",
		VRAM:            "16 GB",
		MemoryType:      "GDDR6 (320 GB/s)",
		SystemRAMHint:   "约 12.7 GB（开启高内存约 51 GB）",
		Precision:       "FP16 / INT8（无原生 BF16）",
		SupportsHighMem: true,
		CUDACompatible:  true,
		EstCUPerHour:    1.17,
		TierHint:        "Free / Pro / PAYG",
		Summary:         "最低耗电入门卡，适合轻量 SD1.5 / SDXL 推理、调通工作流与低成本试跑。",
	},
	{
		ID:              "A100",
		DisplayName:     "NVIDIA A100",
		Kind:            "GPU",
		CLIFlag:         "--gpu",
		CLIValue:        "A100",
		ArchName:        "Ampere 架构",
		Architecture:    "NVIDIA Ampere (sm_80 · 7nm · 6,912 CUDA 核)",
		ArchNote:        "第 3 代 Tensor Core 搭配高带宽 HBM2e，大显存稳健科研卡（不支持硬件 FP8）。",
		PeakCompute:     "~312 TFLOPS (BF16/FP16)",
		PerfScore:       78,
		PerfTier:        "A 强力",
		ValueScore:      82,
		ValueLabel:      "均衡高配",
		VRAM:            "40 GB / 80 GB",
		MemoryType:      "HBM2 / HBM2e (1.5–2.0 TB/s)",
		SystemRAMHint:   "约 83 GB（支持 --high-mem 形态）",
		Precision:       "FP16 / BF16 / TF32 / FP64",
		SupportsHighMem: true,
		CUDACompatible:  true,
		EstCUPerHour:    6.80,
		TierHint:        "Pro / PAYG / Pro+",
		Summary:         "高带宽 HBM 经典主力卡，适合高分辨率出图、多 ControlNet、视频生成与微调。",
	},
	{
		ID:              "G4",
		DisplayName:     "NVIDIA RTX PRO 6000 (G4)",
		Kind:            "GPU",
		CLIFlag:         "--gpu",
		CLIValue:        "G4",
		ArchName:        "Blackwell 架构",
		Architecture:    "NVIDIA Blackwell Server (sm_120 · 4nm · 24,064 CUDA 核)",
		ArchNote:        "最新第 5 代 Tensor Core 原生支持 FP4 / FP8，单卡 96 GB GDDR7 显存全系最大。",
		PeakCompute:     "~960 TFLOPS (BF16 稀疏) · ~4,000 TOPS (FP4)",
		PerfScore:       96,
		PerfTier:        "S+ 旗舰",
		ValueScore:      88,
		ValueLabel:      "高阶首选",
		VRAM:            "96 GB",
		MemoryType:      "GDDR7 (~1.6 TB/s · 超大显存)",
		SystemRAMHint:   "高配系统内存（支持 --high-mem）",
		Precision:       "FP16 / BF16 / FP8 / FP4",
		SupportsHighMem: true,
		CUDACompatible:  true,
		EstCUPerHour:    8.70,
		TierHint:        "Pro+ / 高阶配额",
		Summary:         "单卡 96 GB 超大显存且费率不到 H100 一半，可常驻多大模型、长视频与超大工作流。",
	},
	{
		ID:              "H100",
		DisplayName:     "NVIDIA H100",
		Kind:            "GPU",
		CLIFlag:         "--gpu",
		CLIValue:        "H100",
		ArchName:        "Hopper 架构",
		Architecture:    "NVIDIA Hopper (sm_90 · 4nm · 16,896 CUDA 核)",
		ArchNote:        "第 4 代 Tensor Core + FP8 Transformer Engine，HBM3 带宽高达 3.35 TB/s。",
		PeakCompute:     "~989 TFLOPS (BF16/FP16) · ~1,979 TFLOPS (FP8)",
		PerfScore:       100,
		PerfTier:        "S+ 旗舰",
		ValueScore:      62,
		ValueLabel:      "高耗旗舰",
		VRAM:            "80 GB",
		MemoryType:      "HBM3 (3.35 TB/s)",
		SystemRAMHint:   "高配系统内存（支持 --high-mem）",
		Precision:       "FP16 / BF16 / FP8 Transformer Engine",
		SupportsHighMem: true,
		CUDACompatible:  true,
		EstCUPerHour:    18.00,
		TierHint:        "Pro+ 专属",
		Summary:         "纯算力与显存带宽天花板，极速吞吐与 FP8 加速，但 CU 消耗最高，仅建议重度任务选用。",
	},
	{
		ID:              "V5E1",
		DisplayName:     "Google Cloud TPU v5e-1",
		Kind:            "TPU",
		CLIFlag:         "--tpu",
		CLIValue:        "V5E1",
		ArchName:        "TPU v5e 架构",
		Architecture:    "Google TPU v5e ASIC（第 5 代脉动阵列 · 4×128×128 MXU）",
		ArchNote:        "谷歌第 5 代推理优化张量芯片，面向 JAX / PyTorch-XLA 生态，不兼容 CUDA。",
		PeakCompute:     "197 TFLOPS (BF16) · 393 TOPS (INT8)",
		PerfScore:       62,
		PerfTier:        "B 专用主力",
		ValueScore:      78,
		ValueLabel:      "XLA 入门",
		VRAM:            "16 GB",
		MemoryType:      "HBM2e (~819 GB/s)",
		SystemRAMHint:   "固定 TPU 宿主内存（单形态）",
		Precision:       "BF16 / INT8 (JAX / PyTorch-XLA)",
		SupportsHighMem: false,
		CUDACompatible:  false,
		EstCUPerHour:    2.90,
		TierHint:        "Pro / PAYG / Pro+",
		Summary:         "面向 JAX / Flax / PyTorch-XLA 的张量处理器；非 CUDA（原生 ComfyUI 不会走 TPU 加速）。",
	},
	{
		ID:              "V6E1",
		DisplayName:     "Google Cloud TPU v6e-1 (Trillium)",
		Kind:            "TPU",
		CLIFlag:         "--tpu",
		CLIValue:        "V6E1",
		ArchName:        "Trillium (TPU v6e) 架构",
		Architecture:    "Google TPU v6e Trillium ASIC（第 6 代脉动阵列 · 双 256×256 MXU）",
		ArchNote:        "谷歌最新第 6 代 Trillium 张量芯片，BF16 算力与 HBM3 带宽逼近旗舰 GPU；非 CUDA。",
		PeakCompute:     "918 TFLOPS (BF16) · 1,836 TOPS (FP8)",
		PerfScore:       88,
		PerfTier:        "S 专用旗舰",
		ValueScore:      90,
		ValueLabel:      "XLA 高性价比",
		VRAM:            "32 GB",
		MemoryType:      "HBM3 (~1,638 GB/s)",
		SystemRAMHint:   "固定 TPU 宿主内存（单形态）",
		Precision:       "BF16 / FP8 (JAX / PyTorch-XLA)",
		SupportsHighMem: false,
		CUDACompatible:  false,
		EstCUPerHour:    4.10,
		TierHint:        "Pro / PAYG / Pro+",
		Summary:         "新一代 Trillium TPU，算力与 HBM3 带宽较 v5e 大幅跃升；非 CUDA，适合 JAX/XLA 场景。",
	},
	{
		ID:              "CPU",
		DisplayName:     "CPU (无加速器)",
		Kind:            "CPU",
		CLIFlag:         "",
		CLIValue:        "",
		ArchName:        "x86_64 Xeon 架构",
		Architecture:    "Intel Xeon x86_64（Cascade Lake / Emerald Rapids · AVX-512）",
		ArchNote:        "通用多核服务器 CPU 架构，无独立显存与 Tensor Core，仅靠通用指令集运算。",
		PeakCompute:     "~0.5–1.5 TFLOPS (FP32 CPU)",
		PerfScore:       8,
		PerfTier:        "D 辅助",
		ValueScore:      92,
		ValueLabel:      "打包省钱",
		VRAM:            "无独立显存",
		MemoryType:      "DDR4/DDR5 系统内存",
		SystemRAMHint:   "约 12.7 GB（开启高内存约 51 GB）",
		Precision:       "FP32",
		SupportsHighMem: true,
		CUDACompatible:  false,
		EstCUPerHour:    0.08,
		TierHint:        "Free / Pro / Pro+",
		Summary:         "极低消耗通用 CPU 节点，不适合生图推理，专为构建环境整合包、拉模型或脚本调试设计。",
	},
}

// HardwareCatalog returns a copy of all verified Colab GPU, TPU, and CPU accelerator specifications.
func HardwareCatalog() []HardwareSpec {
	out := make([]HardwareSpec, len(catalog))
	copy(out, catalog)
	return out
}

// LookupHardware resolves a hardware ID (case-insensitive, supporting aliases like "v5e-1"/"v6e-1").
func LookupHardware(id string) (HardwareSpec, bool) {
	norm := normalizeHardwareID(id)
	for _, spec := range catalog {
		if spec.ID == norm {
			return spec, true
		}
	}
	return HardwareSpec{}, false
}

// EstimateHourlyRate returns the reference CU/hr burn rate for a Colab accelerator ID.
func EstimateHourlyRate(id string) float64 {
	if spec, ok := LookupHardware(id); ok {
		return spec.EstCUPerHour
	}
	return 0
}

// BuildNewArgs builds validated `colab new` subcommand arguments for any GPU, TPU, or CPU variant.
func BuildNewArgs(session, hardware string, highMem bool) ([]string, HardwareSpec, error) {
	sess := strings.TrimSpace(session)
	if sess == "" {
		return nil, HardwareSpec{}, fmt.Errorf("session name must not be empty")
	}
	hw := strings.TrimSpace(hardware)
	if hw == "" {
		hw = "CPU"
	}
	spec, ok := LookupHardware(hw)
	if !ok {
		return nil, HardwareSpec{}, fmt.Errorf("unsupported Colab accelerator %q (supported: T4, L4, A100, G4, H100, V5E1, V6E1, CPU)", hardware)
	}
	args := []string{"new", "-s", sess}
	if spec.CLIFlag != "" && spec.CLIValue != "" {
		args = append(args, spec.CLIFlag, spec.CLIValue)
	}
	if highMem && spec.SupportsHighMem {
		args = append(args, "--high-mem")
	}
	return args, spec, nil
}

func normalizeHardwareID(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	s = strings.TrimPrefix(s, "TPU")
	s = strings.TrimPrefix(s, "GPU")
	switch s {
	case "V5E":
		return "V5E1"
	case "V6E", "TRILLIUM":
		return "V6E1"
	default:
		return s
	}
}
