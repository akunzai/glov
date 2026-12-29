import Foundation
import GlovCore
import GlovDaemonAPI

/// What a change to a VM means for its guest (GLOSSARY: Guest setting): the guest settings to apply now, and the
/// pending-work markers that carry them to the next Guest Service session when the guest is not there to apply them.
/// Derived from the VM's vm.json before and after the change, plus what the change asks for that vm.json does not show.
struct GuestSettingChange: Equatable, Sendable {
    /// What a change asks of the guest beyond what vm.json shows.
    enum Request: Hashable, Sendable {
        /// A granted secret's value changed (`secret set`, `secret source`, a subscription sign-in or sign-out).
        case secretValues
        /// The system disk grew (`vm configure --disk-size`): the guest's C: partition follows.
        case diskGrew
        /// `vm configure --dns` again, even with the servers unchanged.
        case dnsAgain
        /// `vm configure --ssh` again, even with the port unchanged: it sets the guest's OpenSSH up again.
        case sshAgain
        /// `vm configure --host-pointer` again, even unchanged.
        case hostPointerAgain
        /// A harness signed in to, or out of, its subscription: its mode is written again even if it looks unchanged.
        case harnessSignIn
    }

    /// The settings to apply now, in the order a session applies them.
    var settings: [GuestSetting] = []
    /// The whole session's reconciliation to run again: an install ended, which held the Windows setup back.
    var sessionPass = false
    /// `harnessMode` is written again even if it looks unchanged.
    var rewritesHarnessMode = false
    /// Markers to leave for the next session, and markers whose work no longer applies.
    var mark: Set<PendingGuestWork> = []
    var clear: Set<PendingGuestWork> = []

    static func derive(from old: VMConfig, to new: VMConfig, requests: Set<Request> = []) -> GuestSettingChange {
        var change = GuestSettingChange()
        var settings: Set<GuestSetting> = []
        let before = old.egress, after = new.egress

        if before?.trust != after?.trust { settings.insert(.trust) }
        if requests.contains(.secretValues) || before?.secrets != after?.secrets || before?.open != after?.open
            || before?.plainSecrets != after?.plainSecrets
        {
            settings.formUnion([.tmpfsSecrets, .gitSignIns])
        }
        if requests.contains(.harnessSignIn) || before?.subscriptions != after?.subscriptions {
            settings.insert(.harnessMode)
        }
        if requests.contains(.dnsAgain) || old.dns != new.dns {
            settings.insert(.dns)
            // Servers set replace DHCP's; none left goes back to DHCP, which a later session must still do.
            if new.dns?.isEmpty ?? true { change.mark.insert(.dnsReset) } else { change.clear.insert(.dnsReset) }
        }
        if new.engine == .qemu, old.isolated != new.isolated {
            settings.insert(.egressProxy)
            if new.isolated { change.clear.insert(.proxyReset) } else { change.mark.insert(.proxyReset) }
        }
        if requests.contains(.sshAgain) || old.sshPort != new.sshPort {
            settings.insert(.ssh)
            change.mark.insert(.sshSetup)
        }
        if requests.contains(.hostPointerAgain) || old.hostPointer != new.hostPointer { settings.insert(.hostPointer) }
        if requests.contains(.diskGrew) {
            settings.insert(.partitionResize)
            change.mark.insert(.partitionResize)
        }
        change.rewritesHarnessMode = requests.contains(.harnessSignIn)
        change.sessionPass = old.install != nil && new.install == nil
        change.settings = GuestSetting.allCases.filter(settings.contains)
        return change
    }

    /// Leaves the markers in the VM's `directory`, for whichever session applies them (`GlovHome.change`).
    func writeMarkers(in directory: String) {
        for work in mark { PendingGuestWork.mark(work, in: directory) }
        for work in clear { PendingGuestWork.clear(work, in: directory) }
    }
}

/// A VM's settings as just saved, with what its guest has to follow. `Dispatcher.guestFollows` takes it: a caller that
/// drops one leaves the change to the guest's next session.
struct SavedSettings: Sendable {
    let config: VMConfig
    let change: GuestSettingChange

    fileprivate init(config: VMConfig, change: GuestSettingChange) { (self.config, self.change) = (config, change) }

    /// For a change that vm.json does not show and a session makes up for by itself, such as a secret's value: it leaves no
    /// markers.
    init(unchanged config: VMConfig, requests: Set<GuestSettingChange.Request>) {
        self.init(config: config, change: .derive(from: config, to: config, requests: requests))
    }
}

extension GlovHome {
    /// Changes VM `name`'s vm.json with `edit`, which may add requests vm.json does not show, and leaves the pending-work
    /// markers the change implies while still holding the vm.json lock, so that of two changes in a row the later one's
    /// markers stay.
    func change(
        _ name: String, requests: Set<GuestSettingChange.Request> = [],
        _ edit: (inout VMConfig, inout Set<GuestSettingChange.Request>) throws -> Void
    ) throws -> SavedSettings {
        var change = GuestSettingChange()
        let config = try update(name) { config in
            let before = config
            var requests = requests
            try edit(&config, &requests)
            change = .derive(from: before, to: config, requests: requests)
            change.writeMarkers(in: config.directory)
        }
        return SavedSettings(config: config, change: change)
    }

    func change(_ name: String, requests: Set<GuestSettingChange.Request> = [], _ edit: (inout VMConfig) throws -> Void) throws -> SavedSettings {
        try change(name, requests: requests) { config, _ in try edit(&config) }
    }
}
