class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.125"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.125/dynapp-shell-agent-0.1.125-darwin-arm64"
      sha256 "c3db60ae2c8201fd6c031923a9800122ed5e362771f0a1c1df487fe4aa920e57"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.125/dynapp-shell-agent-0.1.125-darwin-amd64"
      sha256 "935fbf713ec96e5a480957e1b3f923d00979bf013f54f70c91e605ddfecd6890"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.125/dynapp-shell-agent-0.1.125-linux-arm64"
      sha256 "eebc10bae270a9a8d2706b5d23cbce3631678f5061e83be3e72884178aa0d445"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.125/dynapp-shell-agent-0.1.125-linux-amd64"
      sha256 "53a734da42391dcd79fd4b4bac1dec8b89f24be2ecae5d5d8874569b9b6c646c"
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
