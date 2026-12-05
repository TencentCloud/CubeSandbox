"""Make source-training modules importable by standalone perf tests."""

from pathlib import Path
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts" / "source-training"))
