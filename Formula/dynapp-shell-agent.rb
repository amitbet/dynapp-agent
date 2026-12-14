class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.129"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.129/dynapp-shell-agent-0.1.129-darwin-arm64"
      sha256 "b82ef29c9ae7b64e0e81906450a0c3fc21eac9eaecf0482dfefc630acd44a2d3"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.129/dynapp-shell-agent-0.1.129-darwin-amd64"
      sha256 "ba170251fbaf90c569e11ed1b04be3d5c11335c35863eb1a355a2cdc57b986cb"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.129/dynapp-shell-agent-0.1.129-linux-arm64"
      sha256 "163b1eade8afa1aad789a19c2ed3c9e79b1a136c4ac87db7ea745b2171f0e3e9"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.129/dynapp-shell-agent-0.1.129-linux-amd64"
      sha256 "2cf49f63402093a6b89ecf800edf443840a996569f47197cf7ca998148ed1cb4"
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
