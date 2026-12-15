class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.136"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.136/dynapp-shell-agent-0.1.136-darwin-arm64"
      sha256 "e0f2c7098d6cdf732367c04f757ad3fcfb87c83f3c93f9c90ef75270ad73bc4c"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.136/dynapp-shell-agent-0.1.136-darwin-amd64"
      sha256 "1dc7ac8bc3431b5818b576c56a40743f218ac1e817e92b75d35695a8b7459195"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.136/dynapp-shell-agent-0.1.136-linux-arm64"
      sha256 "caa9e66b1b84ab35281b37b29e333e6d1084ec1acfd1cc5b8e8ee02eadcd15c4"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.136/dynapp-shell-agent-0.1.136-linux-amd64"
      sha256 "794c8c157c964e9cead6bc3696c0b702b7157f90b3440490ee81e6ff10629e73"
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
