"""Every suite that runs Microsoft's Kusto engine runs the same one.

`latest` on this image moves without notice, and e2e/rti/driver.py asserts
which keywords the engine refuses: a floating reference turns that witness into
a failure with no change in this repository.
"""

import pathlib
import re

ROOT = pathlib.Path(__file__).resolve().parents[2]
IMAGE = "mcr.microsoft.com/azuredataexplorer/kustainer-linux:latest"


def pull_references():
    """(file, digest or None) for each place that can pull the engine."""
    found = []
    composes = [*ROOT.glob("docker-compose*.yml"), *ROOT.glob("e2e/*/docker-compose*.yml")]
    for path in composes:
        for line in path.read_text(encoding="utf-8").splitlines():
            m = re.match(r"\s*image:\s*" + re.escape(IMAGE) + r"(?:@(\S+))?\s*$", line)
            if m:
                found.append((path.relative_to(ROOT).as_posix(), m.group(1)))
    run = ROOT / "e2e" / "mcp-eventhouse" / "run.py"
    # Written as two adjacent literals, tag then digest.
    text = re.sub(r'"\s*\n\s*"', "", run.read_text(encoding="utf-8"))
    m = re.search(re.escape(IMAGE) + r"(?:@(sha256:[0-9a-f]+))?", text)
    found.append(("e2e/mcp-eventhouse/run.py", m.group(1)))
    return found


def test_every_kustainer_reference_is_pinned_to_one_digest():
    references = pull_references()
    assert {f for f, _ in references} >= {
        "docker-compose.yml", "e2e/rti/docker-compose.yml", "e2e/mcp-eventhouse/run.py"}
    assert [f for f, digest in references if digest is None] == []
    assert len({digest for _, digest in references}) == 1, references
