class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.122"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.122/dynapp-shell-agent-0.1.122-darwin-arm64"
      sha256 "7874135eceff4d09414eddf8d2d883701ef0f6f478a88835562a18419da42523"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.122/dynapp-shell-agent-0.1.122-darwin-amd64"
      sha256 "8f4b156dc45eaa7b5d52c5687113bc4aa179d25d28811bcf9eddd1fb6d5a4c1c"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.122/dynapp-shell-agent-0.1.122-linux-arm64"
      sha256 "b67aa236a474b45288511d022745428e16b26802923868fcd9050823278bda27"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.122/dynapp-shell-agent-0.1.122-linux-amd64"
      sha256 "664a93795a098438e99aa8653522b270092815f4218de5856bea437403f26d5d"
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
