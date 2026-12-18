# Release packaging

A stable `vX.Y.Z` tag triggers the release workflow. It packages the same Linux executables shipped in the ZIPs, with no additional compilation. nFPM builds DEB, RPM, Arch and Alpine packages for amd64 and arm64. Docker smoke tests install the amd64 packages on Ubuntu, Fedora, openSUSE, Arch and Alpine before publication. ARM64 packages use the corresponding cross-compiled binary.

The manual workflow input is for a **one-time backfill** of a ZIP-only release. It checks the original ZIPs against the published SHA256SUMS, leaves those assets untouched and publishes SHA256SUMS-linux separately. Never replace packages for an existing version. Publish a new tag for changes.

## Updating Homebrew

After publishing a release, render the formula from the published ZIP hashes. Run these commands from the parallax7 checkout with a clean checkout of [homebrew-tap](https://github.com/myrk-kale/homebrew-tap) at `$TAP`.

```sh
tag=$(gh release view --json tagName --jq .tagName)
dir=$(mktemp -d)
gh release download "$tag" --pattern SHA256SUMS --dir "$dir"
python3 packaging/render-formula.py "$tag" "$dir/SHA256SUMS" > "$dir/parallax7.rb"
ruby -c "$dir/parallax7.rb" && cp "$dir/parallax7.rb" "$TAP/Formula/parallax7.rb"
git -C "$TAP" diff -- Formula/parallax7.rb
```

Review the four URLs and hashes, then commit the formula in the tap. The tap workflow runs on Ubuntu. It verifies the macOS and Linux downloads for Intel and ARM with `brew fetch --all-platforms`, then runs `brew install` and `brew test` on Linux. The macOS executables are cross-compiled on Ubuntu and are not run in CI. The main repository requires no write token for the tap.
