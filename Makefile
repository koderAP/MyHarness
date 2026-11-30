.PHONY: build install test test-race eval-build-linux eval-tb-smoke eval-private export-sft

PREFIX ?= /opt/homebrew/bin

build:
	mkdir -p bin
	go build -o bin/harnessd ./cmd/harnessd
	go build -o bin/harness ./cmd/harness

install: build
	install -m 755 bin/harness $(PREFIX)/harness
	install -m 755 bin/harnessd $(PREFIX)/harnessd
	@echo "Installed harness and harnessd to $(PREFIX) — run 'harness' from any directory."

test:
	go test -v ./...

test-race:
	go test -race -v ./...

eval-build-linux:
	mkdir -p evals/bin
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o evals/bin/harness-linux ./cmd/harness

eval-tb-smoke: eval-build-linux
	harbor run \
		--dataset terminal-bench@2.0 \
		--n-tasks 10 \
		--agent-import-path evals.harbor_agent:MyHarnessAgent \
		--model $${HARNESS_EVAL_MODEL:-gpt-5-mini}

eval-private: build
	python3 evals/run_private_eval.py --backend $${HARNESS_EVAL_BACKEND:-native} --model $${HARNESS_EVAL_MODEL:-local/myharness-sys1} --repomap

export-sft: build
	./bin/harness export-sft --mask --out .harness/sft-trajectories.jsonl
