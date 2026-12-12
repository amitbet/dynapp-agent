class DynappShellAgent < Formula
  desc "Local agent so DynApps can use files, network, and processes"
  homepage "https://github.com/amitbet/dynapp-agent"
  version "0.1.121"
  license :cannot_represent

  livecheck do
    url :homepage
    strategy :github_latest
  end

  on_macos do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.121/dynapp-shell-agent-0.1.121-darwin-arm64"
      sha256 "10ed8579afb75147c5fe2037e312e05cf2773a830005ee97fee0212cd797edc3"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.121/dynapp-shell-agent-0.1.121-darwin-amd64"
      sha256 "b7c8fbbd158c6065bed043353303563d01bbd0823f6402b05a70f49126bbd5e5"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.121/dynapp-shell-agent-0.1.121-linux-arm64"
      sha256 "d650107195b6a79f76dee4726b85e9671012117cbbb82aaffbceacb30c796834"
    end
    on_intel do
      url "https://github.com/amitbet/dynapp-agent/releases/download/v0.1.121/dynapp-shell-agent-0.1.121-linux-amd64"
      sha256 "a72bec8ceba62be4ae6fd54d2fe010558c2146c0e40ffb2bf83c8d9e22048b88"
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
