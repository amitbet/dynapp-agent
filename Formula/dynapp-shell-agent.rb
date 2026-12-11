class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.118"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.118/dynapp-shell-agent-0.1.118-darwin-arm64"
      sha256 "9b9f0b5b4377bbf1ac8ebe9070c6c40ddb9672044823ab78c423d106e64ddc88"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.118/dynapp-shell-agent-0.1.118-darwin-amd64"
      sha256 "56faa550d40da24ffdc6b725fa7df8d5dee90cb1a7baf5e713ea124cabe55185"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.118/dynapp-shell-agent-0.1.118-linux-arm64"
      sha256 "c56daf17be014081d6afd64bd6f8e63e3cab55ca4408d058190b2cf0a5b96139"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.118/dynapp-shell-agent-0.1.118-linux-amd64"
      sha256 "9f997b548a152dabc4697bcba05c78f2ff378874094b7fd4ceadf4ad6af4ac02"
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
