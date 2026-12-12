class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.120"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.120/dynapp-shell-agent-0.1.120-darwin-arm64"
      sha256 "f2ededb0a0bd92501d65d899bc136731630242f353e3d3968f20fd839163354e"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.120/dynapp-shell-agent-0.1.120-darwin-amd64"
      sha256 "763aff7a8bdc4c4b2480f412431001c4d4af1d8a614ce7f10920014ed0217019"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.120/dynapp-shell-agent-0.1.120-linux-arm64"
      sha256 "cd25a26c2dcb965382454d8c5ee9e19a02d79dc23f23a991c24b2b2373889d2c"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.120/dynapp-shell-agent-0.1.120-linux-amd64"
      sha256 "b64e7c85060500d0f2ac5ac24837a8e1cca819745cc28155aee55a2ca0ed0be8"
    end
  end

  def install
    bin.install Dir["dynapp-shell-agent*"].first => "dynapp-shell-agent"
  end

  def caveats
    <<~EOS
      Install and start the OS service with:
        dynapp-shell-agent install
        dynapp-shell-agent start
    EOS
  end

  test do
    assert_predicate bin/"dynapp-shell-agent", :executable?
  end
end
