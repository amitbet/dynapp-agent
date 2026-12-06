class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.116"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.116/dynapp-shell-agent-0.1.116-darwin-arm64"
      sha256 "7ceb73988a0bd72efe4f31d48f4e152691b31790fd44ec7b126c8ed07ed9432b"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.116/dynapp-shell-agent-0.1.116-darwin-amd64"
      sha256 "64461cc8e3b25da7c475739d27d7f00fc51ce79488e972df406dbcee637c7c5f"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.116/dynapp-shell-agent-0.1.116-linux-arm64"
      sha256 "f50f6936cee53beb221efe9d1510a3bdaa877aec560e88618991f926bc4ae64d"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.116/dynapp-shell-agent-0.1.116-linux-amd64"
      sha256 "29b5bf2f292df187efa5eca01f8217d6c3108144eaf10e9f40f05f65aa64e3a7"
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
