#!/usr/bin/env bash
# Read-only validation of the daily single-build release contract.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
python3 - "$root" <<'PYTEST'
from pathlib import Path
import re,sys
root=Path(sys.argv[1])
w=(root/'.github/workflows/docker-branch.yml').read_text()
p=(root/'.github/workflows/promote-debug-image.yml').read_text()
assert re.findall(r'^  ([\w-]+):$', w.split('jobs:',1)[1], re.M)==['publish']
assert w.count('uses: docker/build-push-action@')==1
assert 'backend-ci.yml' not in w
assert 'refs/heads/debug' in w and 'debug-image-metadata' in w
assert 'verify-image-provenance.py' in w and 'provenance: mode=max' in w
assert w.index('ci-http-smoke.sh') < w.index('Carbon-copy floating debug tags')
assert 'verification_evidence_sha256' in p and 'source_digest' in p
assert 'docker/build-push-action@' not in p
for workflow in (w,p):
    for action in re.findall(r'uses:\s*([^\s#]+)',workflow):
        if not action.startswith('./'): assert re.fullmatch(r'[a-f0-9]{40}',action.rsplit('@',1)[1]),action
print('Single-build debug image, HTTP check and exact-digest promotion contracts passed')
PYTEST
