#[cfg(feature = "onnx")]
pub mod imp {
    use std::path::Path;
    use std::sync::Mutex;
    use std::time::Instant;

    use ort::environment::Environment;
    use ort::session::builder::GraphOptimizationLevel;
    use ort::session::Session;
    use ort::value::Tensor;
    use tokenizers::Tokenizer;

    use crate::{argmax3, sigmoid, softmax3, Decision};

    pub struct OnnxEngine {
        _env: Environment,
        session: Mutex<Session>,
        tokenizer: Tokenizer,
        max_len: usize,
    }

    impl OnnxEngine {
        pub fn load(model_dir: &Path) -> Result<Self, String> {
            let onnx_path = model_dir.join("router-int8.onnx");
            let tok_path = model_dir.join("tokenizer.json");
            if !onnx_path.exists() {
                return Err(format!("missing {}", onnx_path.display()));
            }
            if !tok_path.exists() {
                return Err(format!("missing {}", tok_path.display()));
            }

            let env = ort::init()
                .with_name("myharness-laya-router")
                .build()
                .map_err(|e| format!("ort env: {e}"))?;

            let session = Session::builder(&env)
                .map_err(|e| format!("ort builder: {e}"))?
                .with_optimization_level(GraphOptimizationLevel::Level3)
                .map_err(|e| format!("ort opt level: {e}"))?
                .with_intra_threads(2)
                .map_err(|e| format!("ort threads: {e}"))?
                .commit_from_file(&onnx_path)
                .map_err(|e| format!("load {}: {e}", onnx_path.display()))?;

            let tokenizer = Tokenizer::from_file(&tok_path)
                .map_err(|e| format!("load {}: {e}", tok_path.display()))?;

            Ok(Self {
                _env: env,
                session: Mutex::new(session),
                tokenizer,
                max_len: 256,
            })
        }

        pub fn predict(&self, prompt: &str, has_attachments: bool) -> Result<Decision, String> {
            let t0 = Instant::now();
            let prefix = if has_attachments {
                "[attachments=yes] "
            } else {
                "[attachments=no] "
            };
            let formatted = format!("{}{}", prefix, prompt.trim());

            let enc = self
                .tokenizer
                .encode(formatted, true)
                .map_err(|e| format!("tokenize: {e}"))?;

            let mut ids: Vec<i64> = enc.get_ids().iter().map(|&x| x as i64).collect();
            let mut mask: Vec<i64> = enc.get_attention_mask().iter().map(|&x| x as i64).collect();
            if ids.len() > self.max_len {
                ids.truncate(self.max_len);
                mask.truncate(self.max_len);
            }
            let seq_len = ids.len().max(1);
            if ids.is_empty() {
                ids.push(0);
                mask.push(1);
            }

            let input_ids = Tensor::from_array(([1usize, seq_len], ids))
                .map_err(|e| format!("input_ids tensor: {e}"))?;
            let attention_mask = Tensor::from_array(([1usize, seq_len], mask))
                .map_err(|e| format!("attention_mask tensor: {e}"))?;

            let mut sess = self.session.lock().map_err(|_| "session lock poisoned".to_string())?;
            let outputs = sess
                .run(ort::inputs![
                    "input_ids" => input_ids,
                    "attention_mask" => attention_mask
                ])
                .map_err(|e| format!("ort run: {e}"))?;

            let (_, tier_slice) = outputs["tier_logits"]
                .try_extract_tensor::<f32>()
                .map_err(|e| format!("extract tier_logits: {e}"))?;
            let (_, ro_slice) = outputs["read_only_logit"]
                .try_extract_tensor::<f32>()
                .map_err(|e| format!("extract read_only_logit: {e}"))?;
            let (_, eff_slice) = outputs["effort_logits"]
                .try_extract_tensor::<f32>()
                .map_err(|e| format!("extract effort_logits: {e}"))?;

            if tier_slice.len() < 3 || ro_slice.is_empty() || eff_slice.len() < 3 {
                return Err("unexpected ONNX output tensor shapes".to_string());
            }

            let tier_probs = softmax3([
                tier_slice[0] as f64,
                tier_slice[1] as f64,
                tier_slice[2] as f64,
            ]);
            let (tier_idx, tier_conf) = argmax3(tier_probs);
            let tier = match tier_idx {
                0 => "local",
                1 => "cheap-api",
                _ => "frontier",
            };

            let read_only_prob = sigmoid(ro_slice[0] as f64);
            let read_only = read_only_prob >= 0.5;

            let eff_probs = softmax3([
                eff_slice[0] as f64,
                eff_slice[1] as f64,
                eff_slice[2] as f64,
            ]);
            let (eff_idx, _) = argmax3(eff_probs);
            let effort = match eff_idx {
                0 => "low",
                1 => "medium",
                _ => "high",
            };

            Ok(Decision {
                tier,
                read_only,
                effort,
                confidence: tier_conf,
                read_only_prob,
                model: "myharness-router-int8",
                latency_ms: t0.elapsed().as_secs_f64() * 1000.0,
            })
        }
    }
}
