"""Render the tap formula from a published release's SHA256SUMS."""
import re
import sys
from pathlib import Path

tag, manifest = sys.argv[1:]
if not re.fullmatch(r"v\d+\.\d+\.\d+", tag):
    raise SystemExit("Expected a stable vX.Y.Z tag")
checksums = {}
for line in Path(manifest).read_text().splitlines():
    digest, name = line.split()
    if not re.fullmatch("[0-9a-f]{64}", digest):
        raise SystemExit("Invalid SHA-256 digest")
    checksums[name] = digest

print(f'''class Parallax7 < Formula
  desc "Local inference gateway for AI coding tools with WebAssembly extensions"
  homepage "https://github.com/myrk-kale/parallax7"
  version "{tag[1:]}"
  license "MIT"''')
for system, platform in (("macos", "darwin"), ("linux", "linux")):
    print(f"\n  on_{system} do")
    for cpu, arch in (("arm", "arm64"), ("intel", "amd64")):
        archive = f"parallax7-{tag}-{platform}-{arch}.zip"
        print(f'''    on_{cpu} do
      url "https://github.com/myrk-kale/parallax7/releases/download/{tag}/{archive}"
      sha256 "{checksums[archive]}"
    end''')
    print("  end")
print('''
  def install
    bin.install "parallax7"
  end

  test do
    assert_match "watch", shell_output("#{bin}/parallax7 server logs --help 2>&1")
  end
end''')
