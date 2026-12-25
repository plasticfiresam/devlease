#!/usr/bin/env python3
"""Generate SHA256SUMS and a Homebrew formula from the four release archives."""

import argparse
import hashlib
import os
from pathlib import Path


def prepare(tag, dist):
    version = tag.removeprefix('v')
    repository = os.environ.get('GITHUB_REPOSITORY', 'plasticfiresam/devlease')
    homepage = f'https://github.com/{repository}'
    sums = []
    platforms = []
    # Require every target before publishing, even if a runner's architecture changes.
    for system, goos in [('macos', 'darwin'), ('linux', 'linux')]:
        platforms.append(f'  on_{system} do')
        for cpu, goarch in [('arm', 'arm64'), ('intel', 'amd64')]:
            archive = f'devlease-{version}-{goos}-{goarch}.tar.gz'
            with (dist / archive).open('rb') as stream:
                digest = hashlib.file_digest(stream, 'sha256').hexdigest()
            sums.append(f'{digest}  {archive}\n')
            platforms.extend([
                f'    on_{cpu} do',
                f'      url "{homepage}/releases/download/{tag}/{archive}"',
                f'      sha256 "{digest}"',
                '    end',
            ])
        platforms.extend(['  end', ''])

    (dist / 'SHA256SUMS').write_text(''.join(sums))
    platform_blocks = '\n'.join(platforms)
    (dist / 'devlease.rb').write_text(f'''class Devlease < Formula
  desc "Share iOS simulators and Android emulators across local clients"
  homepage "{homepage}"
  version "{version}"
  license "MIT"

{platform_blocks}
  def install
    bin.install "devlease"
  end

  test do
    ENV["DEVLEASE_DIR"] = testpath/"registry"
    system bin/"devlease", "db", "stats"
  end
end
''')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('tag')
    parser.add_argument('dist', type=Path)
    args = parser.parse_args()
    prepare(args.tag, args.dist)
