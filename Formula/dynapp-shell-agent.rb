class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.137"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.137/dynapp-shell-agent-0.1.137-darwin-arm64"
      sha256 "4ada8128530230094e76103b7c2980c38454d0b147cd1f50a3769cf2d0549009"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.137/dynapp-shell-agent-0.1.137-darwin-amd64"
      sha256 "0b37c3a14ec45739e2e0de4554aba96dd7e60f233222c67cc9cf187504dec857"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.137/dynapp-shell-agent-0.1.137-linux-arm64"
      sha256 "d9fbedaa0baad67cea2bff71447dfd1e96f8528f3ec56a2f347ed403ea6b8354"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.137/dynapp-shell-agent-0.1.137-linux-amd64"
      sha256 "7e5f9fcbc6772d5813aa9b2a37ca8881e18d10e3a8b91debc88d522ba614e71a"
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
