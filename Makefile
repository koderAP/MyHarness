.PHONY: build test test-race eval-build-linux eval-tb-smoke export-sft

build:
	mkdir -p bin
	go build -o bin/harnessd ./cmd/harnessd
	go build -o bin/harness ./cmd/harness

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

export-sft: build
	./bin/harness export-sft --mask --out .harness/sft-trajectories.jsonl
