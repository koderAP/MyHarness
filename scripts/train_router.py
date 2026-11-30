#!/usr/bin/env python3
"""
Fine-tune a compact non-autoregressive System-1 Decision Router (ModernBERT / DeBERTa-v3-xsmall / MiniLM)
on MyHarness's exact 3-head routing task:
  - Head 1 (Choice): tier      -> local | cheap-api | frontier
  - Head 2 (Noul):   read_only -> bool (calibrated probability)
  - Head 3 (Choice): effort    -> low | medium | high

Data sources:
  1. evals/router_seed.jsonl (curated seed examples)
  2. Optional real run logs harvested from one or more `.harness/harness.db` SQLite databases
  3. Optional extra JSONL files (e.g. SWE-bench / RouteLLM / distilled prompts)

Exports:
  - PyTorch checkpoint + tokenizer (`--out/checkpoint`)
  - INT8 quantized ONNX model (`--out/router-int8.onnx` + `tokenizer.json`) for Rust `laya-router`

Install deps:
    pip install -U torch transformers onnx onnxruntime

Run on Apple Silicon (MPS) or CUDA GPU:
    python3 scripts/train_router.py \
      --base-model microsoft/deberta-v3-xsmall \
      --data evals/router_seed.jsonl \
      --db .harness/harness.db \
      --epochs 8 \
      --out models/myharness-router
"""

import argparse
import json
import random
import sqlite3
from pathlib import Path

import torch
import torch.nn as nn
import torch.nn.functional as F
from torch.utils.data import DataLoader, Dataset
from transformers import AutoConfig, AutoModel, AutoTokenizer

TIERS = ["local", "cheap-api", "frontier"]
EFFORTS = ["low", "medium", "high"]
TIER2ID = {k: i for i, k in enumerate(TIERS)}
EFFORT2ID = {k: i for i, k in enumerate(EFFORTS)}


def load_jsonl(path: Path):
    rows = []
    if not path.exists():
        return rows
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line:
            continue
        obj = json.loads(line)
        if "prompt" in obj and obj.get("tier") in TIER2ID and obj.get("effort") in EFFORT2ID:
            rows.append(
                {
                    "prompt": str(obj["prompt"]),
                    "has_attachments": bool(obj.get("has_attachments", False)),
                    "tier": TIER2ID[obj["tier"]],
                    "read_only": 1.0 if obj.get("read_only", False) else 0.0,
                    "effort": EFFORT2ID[obj["effort"]],
                }
            )
    return rows


def harvest_sqlite(db_path: Path):
    """Auto-label completed runs from a MyHarness SQLite event ledger."""
    rows = []
    if not db_path.exists():
        return rows
    con = sqlite3.connect(str(db_path))
    cur = con.cursor()
    try:
        cur.execute(
            """
            SELECT r.run_id, r.backend, r.model, r.prompt, r.status, r.cost_usd, r.input_tokens,
                   (SELECT COUNT(*) FROM files_touched f WHERE f.run_id = r.run_id) AS nfiles
            FROM runs r
            WHERE r.status = 'completed' AND length(trim(r.prompt)) > 0
            """
        )
        for run_id, backend, model, prompt, status, cost_usd, in_tok, nfiles in cur.fetchall():
            # Strip injected repomap prefix if present
            clean_prompt = prompt
            if "\n\nTask:\n" in clean_prompt:
                clean_prompt = clean_prompt.split("\n\nTask:\n", 1)[1].strip()
            if len(clean_prompt) > 800:
                clean_prompt = clean_prompt[:800]

            has_att = "<attached_file" in prompt or "<attached_image" in prompt
            read_only = 1.0 if (nfiles or 0) == 0 else 0.0

            model_l = (model or "").lower()
            if model_l.startswith("local/") or model_l.startswith("ollama/") or (cost_usd or 0) == 0:
                tier = TIER2ID["local"]
                effort = EFFORT2ID["low"]
            elif (nfiles or 0) >= 4 or (cost_usd or 0) >= 0.25:
                tier = TIER2ID["frontier"]
                effort = EFFORT2ID["high"]
            else:
                tier = TIER2ID["cheap-api"]
                effort = EFFORT2ID["low"] if read_only > 0.5 else EFFORT2ID["medium"]

            rows.append(
                {
                    "prompt": clean_prompt,
                    "has_attachments": has_att,
                    "tier": tier,
                    "read_only": read_only,
                    "effort": effort,
                }
            )
    finally:
        con.close()
    return rows


def format_input(prompt: str, has_attachments: bool) -> str:
    prefix = "[attachments=yes] " if has_attachments else "[attachments=no] "
    return prefix + prompt.strip()


class RoutingDataset(Dataset):
    def __init__(self, rows, tokenizer, max_len=256):
        self.rows = rows
        self.tokenizer = tokenizer
        self.max_len = max_len

    def __len__(self):
        return len(self.rows)

    def __getitem__(self, idx):
        r = self.rows[idx]
        enc = self.tokenizer(
            format_input(r["prompt"], r["has_attachments"]),
            truncation=True,
            max_length=self.max_len,
            padding="max_length",
            return_tensors="pt",
        )
        return {
            "input_ids": enc["input_ids"].squeeze(0),
            "attention_mask": enc["attention_mask"].squeeze(0),
            "tier": torch.tensor(r["tier"], dtype=torch.long),
            "read_only": torch.tensor(r["read_only"], dtype=torch.float32),
            "effort": torch.tensor(r["effort"], dtype=torch.long),
        }


class System1DecisionRouter(nn.Module):
    """Non-autoregressive 3-head System-1 decision model (Choice + Noul + Choice)."""

    def __init__(self, base_model_name: str):
        super().__init__()
        self.config = AutoConfig.from_pretrained(base_model_name)
        self.encoder = AutoModel.from_pretrained(base_model_name, config=self.config)
        hidden = self.config.hidden_size
        self.dropout = nn.Dropout(0.1)
        self.tier_head = nn.Linear(hidden, len(TIERS))
        self.read_only_head = nn.Linear(hidden, 1)
        self.effort_head = nn.Linear(hidden, len(EFFORTS))

    def forward(self, input_ids, attention_mask):
        out = self.encoder(input_ids=input_ids, attention_mask=attention_mask)
        # Mean pooling over non-padding tokens
        mask = attention_mask.unsqueeze(-1).float()
        pooled = (out.last_hidden_state * mask).sum(dim=1) / mask.sum(dim=1).clamp(min=1e-6)
        h = self.dropout(pooled)
        return (
            self.tier_head(h),
            self.read_only_head(h).squeeze(-1),
            self.effort_head(h),
        )


def brier_loss_multiclass(logits, targets, num_classes):
    probs = F.softmax(logits, dim=-1)
    one_hot = F.one_hot(targets, num_classes=num_classes).float()
    return ((probs - one_hot) ** 2).mean()


def select_device():
    if torch.cuda.is_available():
        return torch.device("cuda")
    if getattr(torch.backends, "mps", None) and torch.backends.mps.is_available():
        return torch.device("mps")
    return torch.device("cpu")


def export_onnx_int8(model, tokenizer, out_dir: Path, max_len: int):
    model.eval().to("cpu")
    dummy = tokenizer(
        format_input("Explain how store.go works", False),
        truncation=True,
        max_length=max_len,
        padding="max_length",
        return_tensors="pt",
    )
    fp32_path = out_dir / "router-fp32.onnx"
    torch.onnx.export(
        model,
        (dummy["input_ids"], dummy["attention_mask"]),
        str(fp32_path),
        input_names=["input_ids", "attention_mask"],
        output_names=["tier_logits", "read_only_logit", "effort_logits"],
        dynamic_axes={
            "input_ids": {0: "batch", 1: "seq"},
            "attention_mask": {0: "batch", 1: "seq"},
            "tier_logits": {0: "batch"},
            "read_only_logit": {0: "batch"},
            "effort_logits": {0: "batch"},
        },
        opset_version=17,
    )
    tokenizer.save_pretrained(out_dir)

    try:
        from onnxruntime.quantization import QuantType, quantize_dynamic

        int8_path = out_dir / "router-int8.onnx"
        quantize_dynamic(str(fp32_path), str(int8_path), weight_type=QuantType.QInt8)
        print(f"Exported INT8 ONNX model -> {int8_path}")
    except Exception as exc:
        print(f"Exported FP32 ONNX -> {fp32_path} (INT8 quantization skipped: {exc})")


def main():
    ap = argparse.ArgumentParser(description="Fine-tune MyHarness System-1 Decision Router")
    ap.add_argument("--base-model", default="sentence-transformers/all-MiniLM-L6-v2",
                    help="Encoder backbone (e.g. sentence-transformers/all-MiniLM-L6-v2, microsoft/deberta-v3-xsmall, answerdotai/ModernBERT-base)")
    ap.add_argument("--data", nargs="+", default=["evals/router_seed.jsonl"], help="JSONL training files")
    ap.add_argument("--db", nargs="*", default=[], help="Optional .harness/harness.db files to harvest real trajectories")
    ap.add_argument("--epochs", type=int, default=10)
    ap.add_argument("--batch-size", type=int, default=8)
    ap.add_argument("--lr", type=float, default=3e-5)
    ap.add_argument("--max-len", type=int, default=256)
    ap.add_argument("--seed", type=int, default=42)
    ap.add_argument("--out", default="models/myharness-router")
    args = ap.parse_args()

    random.seed(args.seed)
    torch.manual_seed(args.seed)

    rows = []
    for p in args.data:
        rows.extend(load_jsonl(Path(p)))
    for db in args.db:
        harvested = harvest_sqlite(Path(db))
        print(f"Harvested {len(harvested)} labeled runs from {db}")
        rows.extend(harvested)

    if len(rows) < 8:
        raise SystemExit(f"Not enough training rows ({len(rows)}); add more examples to --data")

    random.shuffle(rows)
    split = max(1, int(len(rows) * 0.8))
    train_rows, val_rows = rows[:split], rows[split:]
    print(f"Dataset: {len(train_rows)} train / {len(val_rows)} val examples | backbone={args.base_model}")

    device = select_device()
    print(f"Training on device: {device}")

    tokenizer = AutoTokenizer.from_pretrained(args.base_model)
    model = System1DecisionRouter(args.base_model).to(device)

    train_loader = DataLoader(RoutingDataset(train_rows, tokenizer, args.max_len), batch_size=args.batch_size, shuffle=True)
    val_loader = DataLoader(RoutingDataset(val_rows, tokenizer, args.max_len), batch_size=args.batch_size)
    opt = torch.optim.AdamW(model.parameters(), lr=args.lr, weight_decay=0.01)

    for epoch in range(1, args.epochs + 1):
        model.train()
        total_loss = 0.0
        for batch in train_loader:
            opt.zero_grad()
            tier_l, ro_l, eff_l = model(batch["input_ids"].to(device), batch["attention_mask"].to(device))
            y_tier = batch["tier"].to(device)
            y_ro = batch["read_only"].to(device)
            y_eff = batch["effort"].to(device)

            # Composite RLCD-inspired loss: Cross-Entropy + Brier calibration penalty
            loss = (
                F.cross_entropy(tier_l, y_tier)
                + 0.25 * brier_loss_multiclass(tier_l, y_tier, len(TIERS))
                + F.binary_cross_entropy_with_logits(ro_l, y_ro)
                + 0.75 * F.cross_entropy(eff_l, y_eff)
            )
            loss.backward()
            opt.step()
            total_loss += loss.item()

        model.eval()
        tier_ok = ro_ok = eff_ok = n_val = 0
        with torch.no_grad():
            for batch in val_loader:
                tier_l, ro_l, eff_l = model(batch["input_ids"].to(device), batch["attention_mask"].to(device))
                tier_ok += (tier_l.argmax(dim=-1).cpu() == batch["tier"]).sum().item()
                ro_ok += ((torch.sigmoid(ro_l).cpu() >= 0.5).float() == batch["read_only"]).sum().item()
                eff_ok += (eff_l.argmax(dim=-1).cpu() == batch["effort"]).sum().item()
                n_val += len(batch["tier"])
        print(
            f"epoch {epoch:02d}/{args.epochs}  loss={total_loss/len(train_loader):.4f}  "
            f"val_tier={tier_ok/max(1,n_val):.1%}  val_ro={ro_ok/max(1,n_val):.1%}  val_effort={eff_ok/max(1,n_val):.1%}"
        )

    out_dir = Path(args.out)
    out_dir.mkdir(parents=True, exist_ok=True)
    torch.save(model.state_dict(), out_dir / "router_state.pt")
    (out_dir / "labels.json").write_text(json.dumps({"tiers": TIERS, "efforts": EFFORTS}, indent=2))
    export_onnx_int8(model, tokenizer, out_dir, args.max_len)


if __name__ == "__main__":
    main()
