import Foundation
import Glibc

// The four Darwin calls and one Darwin signature ParserStack uses, on top of
// glibc's. The parse still gets a stack that fits, on a thread it waits for.

typealias QoSClass = Int32

func qos_class_self() -> QoSClass { 0 }

func pthread_attr_set_qos_class_np(
    _ attributes: UnsafeMutablePointer<pthread_attr_t>, _ qos: QoSClass, _ relativePriority: Int32
) -> Int32 { 0 }

/// The highest address of `thread`'s stack, as Darwin reports it.
func pthread_get_stackaddr_np(_ thread: pthread_t) -> UnsafeMutableRawPointer? {
    let (lowest, size) = stack(of: thread)
    return lowest.map { $0 + size }
}

func pthread_get_stacksize_np(_ thread: pthread_t) -> Int { stack(of: thread).size }

// glibc declares this only under _GNU_SOURCE.
@_silgen_name("pthread_getattr_np")
private func pthread_getattr_np(_ thread: pthread_t, _ attributes: UnsafeMutablePointer<pthread_attr_t>) -> Int32

private func stack(of thread: pthread_t) -> (lowest: UnsafeMutableRawPointer?, size: Int) {
    var attributes = pthread_attr_t()
    var lowest: UnsafeMutableRawPointer?
    var size = 0
    guard pthread_getattr_np(thread, &attributes) == 0 else { return (nil, 0) }
    pthread_attr_getstack(&attributes, &lowest, &size)
    pthread_attr_destroy(&attributes)
    return (lowest, size)
}

func pthread_create(
    _ thread: UnsafeMutablePointer<pthread_t?>, _ attributes: UnsafePointer<pthread_attr_t>,
    _ start: @convention(c) (UnsafeMutableRawPointer) -> UnsafeMutableRawPointer?, _ context: UnsafeMutableRawPointer
) -> Int32 {
    var made = pthread_t()
    let status = Glibc.pthread_create(&made, attributes, unsafeBitCast(start, to: (@convention(c) (UnsafeMutableRawPointer?) -> UnsafeMutableRawPointer?).self), context)
    if status == 0 { thread.pointee = made }
    return status
}
