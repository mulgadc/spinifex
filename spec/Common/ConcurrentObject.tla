---- MODULE ConcurrentObject ----

CONSTANT Threads
ASSUME Threads /= {}

InvokeMethod(t, name, args)

ObserveResult(t, ret)

====
