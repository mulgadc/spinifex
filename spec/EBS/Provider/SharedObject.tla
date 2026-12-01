---- MODULE SharedObject ----
(* The boundary between a set of processes and an object they share:
   a process invokes an operation, and the object later responds. The
   precise meaning of each operation is defined elsewhere. Vocabulary
   is borrowed from Herlihy & Wing, "Linearizability" (1990).

   Usage: instantiate once per boundary, as the shared ground of an
   assume-guarantee contract. Each half has exactly one owner, so specs
   compose by conjunction (Lamport, Specifying Systems, ch. 10). Processes
   own inv: InvocationInit and Invoke belong to the caller assumption.
   The object owns res: ResponseInit and Respond belong to the guarantee.
   A spec never writes, initialises or steps the other side's variable; it
   may only read it, to decide when to act. *)

EXTENDS Naturals

\* The set of processes that are able to invoke operations on the object.
CONSTANT Processes
ASSUME Processes /= {}

\* The set of operations exposed by the object.
CONSTANT Operations
ASSUME Operations /= {}

\* The set of arguments that each operation may be invoked with.
CONSTANT Arguments \* Arguments[op] = [key : Vals, ...]

\* Every termination condition, and it's set of possible return values, that
\* each operation may respond with.
CONSTANT Terminations \* Terminations[op] = [term : Vals, ...]
ASSUME DOMAIN Arguments = Operations
ASSUME DOMAIN Terminations = Operations

\* The placeholder value that indicates absence.
CONSTANT None
ASSUME None \notin Processes \union Operations

\* The last invocation made by each process, and it's observed response (if
\* any). The bit field forms a two-phase handshake (see rdy and ack in
\* Specifying Systems, ch. 3), which allows one to determine if the last response
\* is stale.
VARIABLE inv \* inv[p] = [bit, op, args]
VARIABLE res \* res[p] = [bit, term, val]

\* ---- State queries ----

\* TRUE iff process p is waiting for a response to an invocation.
Pending(p)        == inv[p].bit /= res[p].bit

\* Process p's last invocation.
LastInvocation(p) == IF inv[p].op /= None
                     THEN [op |-> inv[p].op, args |-> inv[p].args]
                     ELSE None

\* The last response observed by process p. None if p is waiting on an inflight operation.
LastResponse(p)   == IF /\ LastInvocation(p) /= None
                        /\ ~Pending(p)
                     THEN [term |-> res[p].term, val |-> res[p].val]
                     ELSE None

\* ---- Typed sets ----

\* The set of every possible invocation. Derived from the object's signature.
Invocations == UNION {{[op |-> op, args |-> a] : a \in Arguments[op]} : op \in Operations}

\* The set of every possible response to each operation. Derived from the object's signature.
Responses(op) == UNION {{[term |-> t, val |-> v] : v \in Terminations[op][t]} : t \in DOMAIN Terminations[op]}

\* ---- Initial states ----

\* No process has invoked anything, and no responses have been observed.
InvocationInit == inv = [p \in Processes |-> [bit |-> 0, op |-> None, args |-> None]]
ResponseInit   == res = [p \in Processes |-> [bit |-> 0, term |-> None, val |-> None]]

\* ---- Actions ----

\* Free process p invokes operation op (with provided args) on the object.
Invoke(p, op, args) ==
  /\ ~Pending(p)
  /\ inv' = [inv EXCEPT ![p] = [bit  |-> 1 - @.bit,
                                op   |-> op,
                                args |-> args]]
  /\ UNCHANGED res

\* The object completes process p's pending operation, and p observes the response.
Respond(p, term, val) ==
  /\ Pending(p)
  /\ res' = [res EXCEPT ![p] = [bit  |-> inv[p].bit,
                                term |-> term,
                                val  |-> val]]
  /\ UNCHANGED inv

\* ---- Type invariant ----

SharedObjectTypeOK ==
  \A p \in Processes :
    /\ inv[p].bit \in {0, 1}
    /\ res[p].bit \in {0, 1}
    \* If there is an operation in progress, then p must have made a valid invocation.
    /\ Pending(p) => LastInvocation(p) \in Invocations
    \* If there is no operation in progress, but an operation has been invoked, then p must
    \* have observed a valid response.
    /\ (~Pending(p) /\ LastInvocation(p) /= None) => LastResponse(p) \in Responses(inv[p].op)

====
