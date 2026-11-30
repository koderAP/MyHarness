#!/usr/bin/env python3
"""
Export convaiinnovations/laya (ModernBERT-large, ~421M) to an INT8 quantized ONNX
checkpoint (~200 MB) for ultra-low-memory Rust inference (`crates/laya-router --features onnx`).

Usage:
    pip install -U torch transformers optimum onnxruntime
    python3 scripts/export-laya-onnx.py --out models/laya-onnx
"""

import argparse
from pathlib import Path


def main():
    ap = argparse.ArgumentParser(description="Export Laya ModernBERT-large to INT8 ONNX")
    ap.add_argument("--model", default="convaiinnovations/laya", help="Hugging Face model ID")
    ap.add_argument("--out", default="models/laya-onnx", help="Output directory")
    args = ap.parse_args()

    out_dir = Path(args.out)
    out_dir.mkdir(parents=True, exist_ok=True)

    from optimum.onnxruntime import ORTModelForSequenceClassification, ORTQuantizer
    from optimum.onnxruntime.configuration import AutoQuantizationConfig
    from transformers import AutoTokenizer

    print(f"Exporting {args.model} -> {out_dir} (FP32 ONNX)...")
    tokenizer = AutoTokenizer.from_pretrained(args.model)
    tokenizer.save_pretrained(out_dir)

    ort_model = ORTModelForSequenceClassification.from_pretrained(args.model, export=True)
    ort_model.save_pretrained(out_dir)

    print("Quantizing to INT8 (dynamic ARM64/Apple Silicon)...")
    quantizer = ORTQuantizer.from_pretrained(out_dir)
    qconfig = AutoQuantizationConfig.arm64(is_static=False, per_channel=False)
    quantizer.quantize(save_dir=out_dir, quantization_config=qconfig)
    print(f"Done! Quantized model saved in {out_dir}")


if __name__ == "__main__":
    main()
