class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.131"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.131/dynapp-shell-agent-0.1.131-darwin-arm64"
      sha256 "bdceb098c7e5e38e07e5730afd4b4441d1dfc327928901ae5f266a8570f0b71e"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.131/dynapp-shell-agent-0.1.131-darwin-amd64"
      sha256 "8ee17f0cb946ca808becb479eb71eb488b40ff9e2c969cd338be44aaa70e485a"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.131/dynapp-shell-agent-0.1.131-linux-arm64"
      sha256 "ff045dd78f7aede9dfe72991bf858a45473a54cd2037f49eb6bee5a86e2cb363"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.131/dynapp-shell-agent-0.1.131-linux-amd64"
      sha256 "17f9c45f55c0112354d4b20824f37ae4960e44d94572d9cf01d2a58725e73692"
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
