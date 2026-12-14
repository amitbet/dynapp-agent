class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.134"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.134/dynapp-shell-agent-0.1.134-darwin-arm64"
      sha256 "e0cdf5c0151e81b1c24f89d0ef27a32fac738a23d61218615c206a4723673b54"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.134/dynapp-shell-agent-0.1.134-darwin-amd64"
      sha256 "94ef7487874b0446fee9ad0425923fed1e66b4b03325ff97dae791628334dce0"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.134/dynapp-shell-agent-0.1.134-linux-arm64"
      sha256 "c35b19ac9f5c598a84dd4044223b4cf528f8765fb6ec2ecdbddf36964b4d1464"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.134/dynapp-shell-agent-0.1.134-linux-amd64"
      sha256 "287d210923c67fddbeb3d8c34790446cb42f44d6e780741b1847278283fc1b6c"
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
