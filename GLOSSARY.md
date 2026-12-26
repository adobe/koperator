# Koperator

The words for how Koperator manages Kafka clusters on Kubernetes.

## Language

### Broker data

**Data check**:
The question whether a broker or disk still holds data, asked before it is deleted.

**Empty**:
Kafka confirms that the broker or disk holds no replicas. A broker that is down cannot be asked for its disks: it is
**Empty** when every live broker agrees that Kafka assigns nothing to it.

**Present**:
A drain can still move something: Kafka assigns replicas to the broker, or the disk holds replicas. A broker that holds
only replicas which Kafka does not assign to it is **Unknown**.

**Unknown**:
It cannot be proven that the broker or disk is **Empty** or that it is **Present**. Its data is kept.
_Avoid_: empty, assumed empty

**Gone**:
The storage of a broker or disk no longer exists, so there is no data left to keep. This is not the same as **Empty**.
_Avoid_: empty

### Cruise Control operations

**Target**:
A broker, or one disk of a broker, that a `CruiseControlOperation` acts on.
