// Minimal DynApp Wasm server ABI v1 reactor that throws and catches a C++
// exception on every call. It proves the agent runs code built with
// wasi-sdk's Wasm exception handling (-fwasm-exceptions, the standard
// exnref encoding). Rebuild with ./build.sh.
#include <stdexcept>
#include <string>
#include <cstdlib>

#define DYNAPP_IMPORT(name) __attribute__((import_module("dynapp"), import_name(name)))

extern "C" {
DYNAPP_IMPORT("input_len") int dynapp_input_len(void);
DYNAPP_IMPORT("input_read") void dynapp_input_read(char *ptr);
DYNAPP_IMPORT("output_write") void dynapp_output_write(const char *ptr, int len);
}

namespace {

struct Thrown : std::runtime_error {
  int depth;
  Thrown(const std::string &message, int depth) : std::runtime_error(message), depth(depth) {}
};

// Unwinds through a few frames with destructors before the catch.
struct Guard {
  int *count;
  ~Guard() { ++*count; }
};

int unwound = 0;

void dive(int depth, const std::string &input) {
  Guard guard{&unwound};
  if (depth == 0) throw Thrown("thrown from depth with input of " + std::to_string(input.size()) + " bytes", 3);
  dive(depth - 1, input);
}

void reply(const std::string &text) { dynapp_output_write(text.data(), static_cast<int>(text.size())); }

}  // namespace

extern "C" __attribute__((export_name("dynapp_call"))) void dynapp_call(void) {
  std::string input(static_cast<size_t>(dynapp_input_len()), '\0');
  if (!input.empty()) dynapp_input_read(input.data());
  try {
    dive(3, input);
    reply("{\"ok\":false,\"error\":{\"message\":\"no exception\"}}");
  } catch (const Thrown &error) {
    std::string message = error.what();
    reply("{\"ok\":true,\"result\":{\"caught\":\"" + message + "\",\"depth\":" + std::to_string(error.depth) +
          ",\"unwound\":" + std::to_string(unwound) + "}}");
  } catch (...) {
    reply("{\"ok\":false,\"error\":{\"message\":\"unexpected exception\"}}");
  }
}
