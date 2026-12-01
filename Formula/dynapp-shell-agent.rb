class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.115"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.115/dynapp-shell-agent-0.1.115-darwin-arm64"
      sha256 "767da640f4acde2816f4950168c0db5936f4f839be3efb743a0feb1f975046e9"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.115/dynapp-shell-agent-0.1.115-darwin-amd64"
      sha256 "4fdfc00ec2a7bace54ed9ed7c480776b6fb79c61604848100b4a5f4a7db2134b"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.115/dynapp-shell-agent-0.1.115-linux-arm64"
      sha256 "0ebe69c9e56532e604d6b4b2de2cdb7c201315999edb41265ff5471903aea602"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.115/dynapp-shell-agent-0.1.115-linux-amd64"
      sha256 "7d4a17b1b30452cd9a4ae885ecf4d0eaf408dbe70f5c9b62935d4f5ff63312ad"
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
