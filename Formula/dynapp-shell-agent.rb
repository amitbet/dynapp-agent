class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.128"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.128/dynapp-shell-agent-0.1.128-darwin-arm64"
      sha256 "80393596f372f5bedefef484922eff9304444ab6dec421e8fe4041da56637433"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.128/dynapp-shell-agent-0.1.128-darwin-amd64"
      sha256 "afccb2bdfafc42adbcd852f68a18eec014a21a3752c39fa0f2646795ef1a8a47"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.128/dynapp-shell-agent-0.1.128-linux-arm64"
      sha256 "92fa846e74abc8b8da99e526b2fd244f68d723bfda44aabf9cb293df7c79afb0"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.128/dynapp-shell-agent-0.1.128-linux-amd64"
      sha256 "158668edda209aab5cfbef98f8939b5a6f59aacdd0a29f38fa47259a8bd0e0d3"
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
