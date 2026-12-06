class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.117"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.117/dynapp-shell-agent-0.1.117-darwin-arm64"
      sha256 "d4cda8cedd758cd5340c584c8eb6d0751fdaf6f8259ca0f5902cf51f10c995b5"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.117/dynapp-shell-agent-0.1.117-darwin-amd64"
      sha256 "3b420cf2dc8daae48298eb4f802af734a1cf288190ed919b3c67107c27b431db"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.117/dynapp-shell-agent-0.1.117-linux-arm64"
      sha256 "a4a2d23424deefa4b84f7aecd1e6011ffd79159efccd7c02cbeeb9afaaa088c4"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.117/dynapp-shell-agent-0.1.117-linux-amd64"
      sha256 "f1841e48182cf6cc54197566f54ef9900fb32ed79541066215976a8d7a54c9d2"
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
