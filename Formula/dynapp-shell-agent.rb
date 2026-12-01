class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.114"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.114/dynapp-shell-agent-0.1.114-darwin-arm64"
      sha256 "b623dac6af78460636be7d533e6421589f85519a15414ac4cb8e15d8ab55987f"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.114/dynapp-shell-agent-0.1.114-darwin-amd64"
      sha256 "c2686d38e41490bf5425cbd319882137bac666b59138b9a5ee51a5fe2e63d66c"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.114/dynapp-shell-agent-0.1.114-linux-arm64"
      sha256 "ac5feecb6c88c9501443c1fd61ddfc09659666cfab211660a39fe77cff746a33"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.114/dynapp-shell-agent-0.1.114-linux-amd64"
      sha256 "5d0477f8619955285111aa956e1c7e506510b284c0c6ab8aa8db1fd4416b2ea3"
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
