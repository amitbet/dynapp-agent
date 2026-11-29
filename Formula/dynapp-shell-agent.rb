class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.113"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.113/dynapp-shell-agent-0.1.113-darwin-arm64"
      sha256 "c0357cd86c4a137ff681311190417a0b969a2e79b707e0ea6301116d6f44d229"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.113/dynapp-shell-agent-0.1.113-darwin-amd64"
      sha256 "54e560d2d8d3d890a81bd9a28e7002f2d9f7f266b0366bced26f258e39db38a3"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.113/dynapp-shell-agent-0.1.113-linux-arm64"
      sha256 "0a465a3f2b95f5875f09338484fb375b9344c78ace15b47c3ad25c7a2da8f682"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.113/dynapp-shell-agent-0.1.113-linux-amd64"
      sha256 "e4c9870e1135faad43cef46f3b79bc70547f7c7f11a47feacfecb7b41994c3f5"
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
