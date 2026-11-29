"""Harbor BaseInstalledAgent wrapper for MyHarness (Terminal-Bench 2.0/2.1 & SWE-bench Pro V2).

Usage:
    make eval-build-linux
    harbor run \
        --dataset terminal-bench@2.0 \
        --n-tasks 10 \
        --agent-import-path evals.harbor_agent:MyHarnessAgent \
        --model gpt-5.3-codex
"""

from __future__ import annotations

import os
import shlex
from pathlib import Path

try:
    from harbor.agents.installed.base import BaseInstalledAgent, ExecInput
    from harbor.environments.base import BaseEnvironment
    from harbor.models.agent.context import AgentContext
except ImportError:  # Allows importing/type-checking before `uv tool install harbor`
    BaseInstalledAgent = object  # type: ignore
    ExecInput = dict  # type: ignore
    BaseEnvironment = object  # type: ignore
    AgentContext = object  # type: ignore


DEFAULT_LINUX_BIN = Path(__file__).resolve().parent / "bin" / "harness-linux"


class MyHarnessAgent(BaseInstalledAgent):
    """Installs the static Linux `harness` binary into a Harbor task container and runs it."""

    @staticmethod
    def name() -> str:
        return "myharness"

    def version(self) -> str:
        return "0.1.0"

    @property
    def _install_agent_template_path(self) -> Path:
        return Path(__file__).resolve().parent / "install-harness.sh.j2"

    async def setup(self, environment: BaseEnvironment) -> None:
        bin_path = Path(os.environ.get("HARNESS_LINUX_BIN", str(DEFAULT_LINUX_BIN)))
        if not bin_path.exists():
            raise FileNotFoundError(
                f"Linux harness binary not found at {bin_path}. Run `make eval-build-linux` first."
            )
        await environment.upload_file(str(bin_path), "/usr/local/bin/harness")
        await environment.exec("chmod +x /usr/local/bin/harness")

    def create_run_agent_commands(self, instruction: str) -> list[ExecInput]:
        backend = os.environ.get("HARNESS_EVAL_BACKEND", "native")
        model = getattr(self, "model_name", None) or os.environ.get("HARNESS_EVAL_MODEL", "gpt-5.3-codex")
        max_usd = os.environ.get("HARNESS_EVAL_MAX_USD", "1.00")
        base_url = os.environ.get("HARNESS_LOCAL_BASE_URL", "")

        cmd_parts = [
            "/usr/local/bin/harness",
            "run",
            "--backend", shlex.quote(backend),
            "--model", shlex.quote(model),
            "--max-usd", shlex.quote(max_usd),
            "--sandbox", "full",
            "--no-worktree",
            "--quiet",
            "--prompt", shlex.quote(instruction),
        ]
        if base_url:
            cmd_parts.extend(["--base-url", shlex.quote(base_url)])

        env = {}
        for key in ("OPENAI_API_KEY", "CODEX_API_KEY", "ANTHROPIC_API_KEY", "HARNESS_LOCAL_BASE_URL", "HARNESS_LOCAL_API_KEY"):
            val = os.environ.get(key)
            if val:
                env[key] = val

        return [
            ExecInput(
                command=" ".join(cmd_parts),
                env=env,
            )
        ]

    def populate_context_post_run(self, context: AgentContext) -> None:
        # Harbor collects artifacts from the container; cost & token breakdown
        # live in `.harness/harness.db` and `harness cost` output.
        return None
