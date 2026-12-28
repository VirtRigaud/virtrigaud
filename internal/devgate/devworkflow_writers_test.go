/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package devgate

// devWriterSteps are the jobs that hold an OIDC token or a write scope and run
// steps of their own, and exactly the steps each may have: the text of every
// shell step, its environment and directory, and the action and inputs of every
// other one (without the commit, which shaPinnedRE checks). checkDevRules holds
// the workflow and its expected copy to them, so that a command cannot be added
// beside a token by changing those two files.
var devWriterSteps = map[string][]devStep{
	"sign-checksums": {
		{
			Name: "Get the files",
			Uses: "actions/download-artifact",
			With: map[string]string{"name": "dev-files", "path": "dev-files"},
		},
		{
			Name: "Install cosign",
			Uses: "sigstore/cosign-installer",
			With: map[string]string{"cosign-release": "v2.6.3"},
		},
		{
			Name:             "Check the files",
			WorkingDirectory: "dev-files",
			Env: map[string]string{"BUILD_FILES": "${{ needs.compare.outputs.files }}", "CHECKSUMS": "${{ needs.assemble.outputs.checksums }}", "OTHER_FILES": `${{ needs.attribute-and-sbom.outputs.attribution }}
${{ needs.attribute-and-sbom.outputs.sboms }}`},
			Run: `echo "${CHECKSUMS}  checksums-dev.txt" | sha256sum --check --strict
diff <(printf '%s\n%s\n' "${BUILD_FILES}" "${OTHER_FILES}" | sort) <(sort checksums-dev.txt)
sha256sum --check --strict --quiet checksums-dev.txt
diff <({ echo checksums-dev.txt; cut -c67- checksums-dev.txt; } | sort) <(ls -A | sort)
`,
		},
		{
			Name: "Sign, and verify as a user would",
			ID:   "sign",
			Env:  map[string]string{"IDENTITY": "https://github.com/${{ github.repository }}/.github/workflows/release-dev.yml@refs/tags/${{ inputs.tag }}"},
			Run: `cosign sign-blob --yes --bundle checksums-dev.txt.bundle dev-files/checksums-dev.txt
cosign verify-blob --bundle checksums-dev.txt.bundle --certificate-identity "${IDENTITY}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com dev-files/checksums-dev.txt
sum="$(sha256sum checksums-dev.txt.bundle | cut -d' ' -f1)"
echo "bundle=${sum}" >> "${GITHUB_OUTPUT}"
`,
		},
		{
			Name: "Keep the signature",
			Uses: "actions/upload-artifact",
			With: map[string]string{"if-no-files-found": "error", "name": "dev-checksums-bundle", "path": "checksums-dev.txt.bundle", "retention-days": "30"},
		},
	},
	"provenance": {
		{
			Name: "Get the files",
			Uses: "actions/download-artifact",
			With: map[string]string{"name": "dev-files", "path": "dev-files"},
		},
		{
			Name: "Install cosign",
			Uses: "sigstore/cosign-installer",
			With: map[string]string{"cosign-release": "v2.6.3"},
		},
		{
			Name:             "Check the files",
			WorkingDirectory: "dev-files",
			Env: map[string]string{"BUILD_FILES": "${{ needs.compare.outputs.files }}", "CHECKSUMS": "${{ needs.assemble.outputs.checksums }}", "OTHER_FILES": `${{ needs.attribute-and-sbom.outputs.attribution }}
${{ needs.attribute-and-sbom.outputs.sboms }}`},
			Run: `echo "${CHECKSUMS}  checksums-dev.txt" | sha256sum --check --strict
diff <(printf '%s\n%s\n' "${BUILD_FILES}" "${OTHER_FILES}" | sort) <(sort checksums-dev.txt)
sha256sum --check --strict --quiet checksums-dev.txt
diff <({ echo checksums-dev.txt; cut -c67- checksums-dev.txt; } | sort) <(ls -A | sort)
`,
		},
		{
			Name: "Write the statement",
			Env:  map[string]string{"PUBLISH": "${{ inputs.publish }}", "TAG": "${{ inputs.tag }}", "WORKFLOW": "https://github.com/${{ github.repository }}/.github/workflows/release-dev.yml@refs/tags/${{ inputs.tag }}"},
			Run: `{ cat dev-files/checksums-dev.txt; (cd dev-files && sha256sum checksums-dev.txt); } > subjects
jq -R -n --arg workflow "${WORKFLOW}" --arg tag "${TAG}" --arg publish "${PUBLISH}" '
  ("\(env.GITHUB_SERVER_URL)/\(env.GITHUB_REPOSITORY)") as $repo | {
    _type: "https://in-toto.io/Statement/v1",
    subject: [inputs | {name: .[66:], digest: {sha256: .[:64]}}],
    predicateType: "https://slsa.dev/provenance/v1",
    predicate: {
      buildDefinition: {
        buildType: "https://slsa-framework.github.io/github-actions-buildtypes/workflow/v1",
        externalParameters: {
          inputs: {tag: $tag, publish: $publish},
          workflow: {ref: env.GITHUB_REF, repository: $repo, path: ".github/workflows/release-dev.yml"}
        },
        internalParameters: {github: {
          actor_id: env.GITHUB_ACTOR_ID,
          event_name: env.GITHUB_EVENT_NAME,
          repository_id: env.GITHUB_REPOSITORY_ID,
          repository_owner_id: env.GITHUB_REPOSITORY_OWNER_ID
        }},
        resolvedDependencies: [{
          uri: "git+\($repo)@\(env.GITHUB_REF)", digest: {gitCommit: env.GITHUB_SHA}
        }]
      },
      runDetails: {
        builder: {id: $workflow},
        metadata: {invocationId: "\($repo)/actions/runs/\(env.GITHUB_RUN_ID)/attempts/\(env.GITHUB_RUN_ATTEMPT)"}
      }
    }
  }' subjects > statement.json
`,
		},
		{
			Name: "Sign, and verify as a user would",
			ID:   "attest",
			Env:  map[string]string{"IDENTITY": "https://github.com/${{ github.repository }}/.github/workflows/release-dev.yml@refs/tags/${{ inputs.tag }}"},
			Run: `cosign attest-blob --yes --statement statement.json --new-bundle-format --bundle provenance-dev.sigstore.json
for f in dev-files/*; do
  cosign verify-blob-attestation --bundle provenance-dev.sigstore.json --new-bundle-format \
    --type slsaprovenance1 --certificate-identity "${IDENTITY}" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com "${f}"
done
sum="$(sha256sum provenance-dev.sigstore.json | cut -d' ' -f1)"
echo "provenance=${sum}" >> "${GITHUB_OUTPUT}"
`,
		},
		{
			Name: "Keep the provenance",
			Uses: "actions/upload-artifact",
			With: map[string]string{"if-no-files-found": "error", "name": "dev-provenance", "path": "provenance-dev.sigstore.json", "retention-days": "30"},
		},
	},
	"push-images": {
		{
			Name: "Get the build",
			Uses: "actions/download-artifact",
			With: map[string]string{"name": "dev-build-a", "path": "a"},
		},
		{
			Name: "Get the images' SBOMs",
			Uses: "actions/download-artifact",
			With: map[string]string{"name": "dev-image-sboms", "path": "image-sboms"},
		},
		{
			Name: "Install cosign",
			Uses: "sigstore/cosign-installer",
			With: map[string]string{"cosign-release": "v2.6.3"},
		},
		{
			Name: "Log in to the registry",
			Uses: "docker/login-action",
			With: map[string]string{"password": "${{ secrets.GITHUB_TOKEN }}", "registry": "ghcr.io", "username": "${{ github.actor }}"},
		},
		{
			Name: "Check the archives and the SBOMs",
			Env:  map[string]string{"ARCHIVES": "${{ needs.compare.outputs.archives }}", "IMAGE_SBOMS": "${{ needs.attribute-and-sbom.outputs.image_sboms }}"},
			Run: `diff <(printf '%s\n' "${ARCHIVES}" | sort) <(cd a/images && sha256sum -- * | sort)
diff <(printf '%s\n' "${IMAGE_SBOMS}" | sort) <(cd image-sboms && sha256sum -- * | sort)
`,
		},
		{
			Name: "Check that no tag exists with other content",
			Env:  map[string]string{"DEV_IMAGE_PREFIX": "ghcr.io/${{ needs.prepare.outputs.owner }}/virtrigaud-dev/", "IMAGES": "${{ needs.compare.outputs.images }}", "TAG": "${{ inputs.tag }}"},
			Run: `for c in manager provider-cloudhypervisor; do
  want="$(jq -er --arg c "${c}" '.[$c]' <<<"${IMAGES}")"
  have="sha256:$(skopeo inspect --raw "oci-archive:a/images/${c}-dev-image.oci.tar" | sha256sum | cut -d' ' -f1)"
  [[ "${have}" == "${want}" ]]
  if skopeo inspect --raw "docker://${DEV_IMAGE_PREFIX}${c}:${TAG}-dev" > there 2> error; then
    if [[ "sha256:$(sha256sum there | cut -d' ' -f1)" != "${want}" ]]; then
      echo "::error::${c}:${TAG}-dev exists with other content; it is never replaced"
      exit 1
    fi
  elif ! grep -q -E ': (manifest unknown|name unknown)(: |"|$)' error; then
    cat error
    exit 1
  fi
done
`,
		},
		{
			Name: "Push the images",
			Env:  map[string]string{"DEV_IMAGE_PREFIX": "ghcr.io/${{ needs.prepare.outputs.owner }}/virtrigaud-dev/", "IMAGES": "${{ needs.compare.outputs.images }}", "TAG": "${{ inputs.tag }}"},
			Run: `for c in manager provider-cloudhypervisor; do
  want="$(jq -er --arg c "${c}" '.[$c]' <<<"${IMAGES}")"
  skopeo copy --preserve-digests "oci-archive:a/images/${c}-dev-image.oci.tar" "docker://${DEV_IMAGE_PREFIX}${c}:${TAG}-dev"
  have="sha256:$(skopeo inspect --raw "docker://${DEV_IMAGE_PREFIX}${c}:${TAG}-dev" | sha256sum | cut -d' ' -f1)"
  [[ "${have}" == "${want}" ]]
done
`,
		},
		{
			Name: "Sign the images and attest their SBOMs, by digest",
			Env:  map[string]string{"DEV_IMAGE_PREFIX": "ghcr.io/${{ needs.prepare.outputs.owner }}/virtrigaud-dev/", "IMAGES": "${{ needs.compare.outputs.images }}"},
			Run: `for c in manager provider-cloudhypervisor; do
  want="$(jq -er --arg c "${c}" '.[$c]' <<<"${IMAGES}")"
  cosign sign --yes --recursive "${DEV_IMAGE_PREFIX}${c}@${want}"
  cosign attest --yes --type spdxjson --predicate "image-sboms/${c}.spdx.json" "${DEV_IMAGE_PREFIX}${c}@${want}"
done
`,
		},
	},
	"upload-assets": {
		{
			Name: "Get the files",
			Uses: "actions/download-artifact",
			With: map[string]string{"name": "dev-files", "path": "dev-files"},
		},
		{
			Name: "Get the signature",
			Uses: "actions/download-artifact",
			With: map[string]string{"name": "dev-checksums-bundle", "path": "dev-files"},
		},
		{
			Name: "Get the provenance",
			Uses: "actions/download-artifact",
			With: map[string]string{"name": "dev-provenance", "path": "dev-files"},
		},
		{
			Name:             "Check the files",
			WorkingDirectory: "dev-files",
			Env:              map[string]string{"BUNDLE": "${{ needs.sign-checksums.outputs.bundle }}", "CHECKSUMS": "${{ needs.assemble.outputs.checksums }}", "FILES": "${{ needs.check-release.outputs.files }}", "PROVENANCE": "${{ needs.provenance.outputs.provenance }}"},
			Run: `diff <(printf '%s\n' "${FILES}" | sort) <(sha256sum -- * | sort)
printf '%s  %s\n' "${CHECKSUMS}" checksums-dev.txt "${BUNDLE}" checksums-dev.txt.bundle \
  "${PROVENANCE}" provenance-dev.sigstore.json | sha256sum --check --strict
`,
		},
		{
			Name: "Upload to the release that was checked",
			Env:  map[string]string{"GH_TOKEN": "${{ github.token }}", "LATEST_ID": "${{ needs.check-release.outputs.latest_id }}", "RELEASE_ID": "${{ needs.check-release.outputs.release_id }}", "STATE": "${{ needs.check-release.outputs.state }}", "TAG": "${{ inputs.tag }}"},
			Run: `newest="$(gh api "repos/${GITHUB_REPOSITORY}/releases/latest" --jq .id)"
gh api "repos/${GITHUB_REPOSITORY}/releases/${RELEASE_ID}" > now.json
now="$(jq -cS 'del(.updated_at, .reactions, .mentions_count, .author) | .assets |= (map({id, name, size, digest, state, updated_at}) | sort_by(.id))' now.json | sha256sum | cut -d' ' -f1)"
if [[ "${newest} ${now}" != "${LATEST_ID} ${STATE}" ]]; then
  echo "::error::the release, or which release is the latest, changed since it was checked; nothing was uploaded"
  exit 1
fi
gh release upload "${TAG}" dev-files/* --repo "${GITHUB_REPOSITORY}"
`,
		},
	},
}
