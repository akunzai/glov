# glov

Canonical product terminology. Existing interfaces may retain older terminology until the planned rename is implemented.

## Language

**glov**:
The product for AI-driven virtual machine workflows.

**AI agent**:
An external AI-driven actor that uses glov to operate environments.
_Avoid_: Guest agent

**Display**:
A VM's virtual display device, ramfb or virtio-gpu: set per VM, it takes effect from the VM's next start.

**Guest setting**:
A state the host wants a guest to hold, which the Guest Service applies in the guest: tmpfs secrets, harness mode,
git sign-ins, trust, the egress proxy of Windows, DNS, SSH, the Windows system partition's size, a password that never expires,
the host pointer. Applied at every Guest Service session and whenever a change affects it.

**Host pointer**:
The Mac's own pointer in `glov view` in the shape a Windows guest asks for, instead of one the guest draws into its screen.

**Guest Service**:
The resident glov service inside a guest that carries out requests from the host.
_Avoid_: Agent, guest agent

**Restored egress**:
The egress settings a VM gets back when it is reverted to a snapshot (or, on a Windows host, reset to its template):
the snapshot's, except that nothing taken away since comes back, and a revert through `glov mcp` widens nothing.

**Screen fit**:
The guest's screen size following the viewer's window; possible only while the VM runs on virtio-gpu.

**VM engine**:
The hypervisor backend that runs a VM: QEMU or Virtualization.framework on macOS, the Host Compute Service on Windows.
_Avoid_: Engine, hypervisor
