#!/bin/bash
# Tag a release: scripts/tag-release.sh vX.Y.Z[-suffix] [commit]
# Refuses a commit not reachable from the version's release branch (v1.18.* from
# postgresql/18, v0.19.* and v1.19.* from main), the rule release.yml checks only
# after the tag is pushed. A tag off its branch is lost by the next release cut
# from the branch (v1.18.3-hep.1's memory release was), so it is never pushed.
set -euo pipefail
tag=${1:?usage: scripts/tag-release.sh vX.Y.Z[-suffix] [commit]}
commit=${2:-HEAD}
case "$tag" in
  v1.18.*) branch=postgresql/18 ;;
  v0.19.* | v1.19.*) branch=main ;;
  *) echo "tag-release: no release branch for $tag" >&2; exit 1 ;;
esac
git fetch -q origin "$branch"
sha=$(git rev-parse --verify "$commit^{commit}")
if ! git merge-base --is-ancestor "$sha" "origin/$branch"; then
  echo "tag-release: $commit ($sha) is not on origin/$branch; merge it there first" >&2
  exit 1
fi
git tag -a "$tag" "$sha" -m "$tag"
git push origin "$tag"
