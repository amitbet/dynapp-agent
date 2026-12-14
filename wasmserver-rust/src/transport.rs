// DynApp Wasm server ABI v1; see shellagent/hosted/wasm_sandbox.go in the
// agent. Outside wasm32 there is no agent: host calls go to the test host.

#[cfg(target_arch = "wasm32")]
mod imp {
    #[link(wasm_import_module = "dynapp")]
    extern "C" {
        fn input_len() -> u32;
        fn input_read(ptr: *mut u8);
        fn output_write(ptr: *const u8, len: u32);
        fn host_call(op: *const u8, op_len: u32, args: *const u8, args_len: u32) -> u32;
        fn host_reply(ptr: *mut u8);
    }

    pub fn read_input() -> Vec<u8> {
        unsafe {
            let mut input = vec![0u8; input_len() as usize];
            if !input.is_empty() {
                input_read(input.as_mut_ptr());
            }
            input
        }
    }

    pub fn write_output(reply: &[u8]) {
        unsafe { output_write(reply.as_ptr(), reply.len() as u32) }
    }

    pub fn call(op: &str, args: &[u8]) -> Vec<u8> {
        unsafe {
            let length = host_call(op.as_ptr(), op.len() as u32, args.as_ptr(), args.len() as u32);
            let mut reply = vec![0u8; length as usize];
            if !reply.is_empty() {
                host_reply(reply.as_mut_ptr());
            }
            reply
        }
    }
}

#[cfg(not(target_arch = "wasm32"))]
mod imp {
    use std::cell::RefCell;

    type TestHost = Box<dyn Fn(&str, &[u8]) -> Vec<u8>>;

    thread_local! {
        static TEST_HOST: RefCell<Option<TestHost>> = RefCell::new(None);
    }

    /// Answers host calls in native tests with {"result":...} or
    /// {"error":{...}}.
    pub fn set_test_host(host: impl Fn(&str, &[u8]) -> Vec<u8> + 'static) {
        TEST_HOST.with(|cell| *cell.borrow_mut() = Some(Box::new(host)));
    }

    pub fn read_input() -> Vec<u8> {
        Vec::new()
    }

    pub fn write_output(_reply: &[u8]) {}

    pub fn call(op: &str, args: &[u8]) -> Vec<u8> {
        TEST_HOST.with(|cell| match cell.borrow().as_ref() {
            Some(host) => host(op, args),
            None => br#"{"error":{"code":"NoHost","message":"host APIs need the DynApp agent (call set_test_host in tests)"}}"#.to_vec(),
        })
    }
}

pub use imp::*;
