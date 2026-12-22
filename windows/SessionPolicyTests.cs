using System;

static class SessionPolicyTests {
    static void Require(bool ok, string name) {
        if (!ok) throw new Exception(name);
    }

    public static void Main() {
        foreach (string mode in new [] { "auto", "always", "manual", "off" }) {
            Require(SessionPolicy.Valid(mode), mode);
            Require(SessionPolicy.Policy(mode, true, true, false, true) == 'K', "local view");
            Require(SessionPolicy.Policy(mode, false, false, false, true) == 'K', "unowned session");
            Require(SessionPolicy.Policy(mode, true, false, true, true) == 'L', "local sign-out");
            if (mode != "auto")
                Require(SessionPolicy.Policy(mode, true, false, false, true) == 'K', "no auto release");
        }
        Require(!SessionPolicy.Valid("invalid"), "unknown mode");
        Require(SessionPolicy.Demand("invalid", false, false, false) == 'D', "fail closed");
        Require(SessionPolicy.Demand("off", true, false, false) == 'D', "disabled");
        Require(SessionPolicy.Demand("manual", false, false, false) == 'M', "manual");
        Require(SessionPolicy.Demand("auto", false, false, false) == 'P', "probe before creation");
        Require(SessionPolicy.Demand("auto", true, false, false) == 'A', "reuse");
        Require(SessionPolicy.Demand("auto", true, true, false) == 'E', "draining");
        Require(SessionPolicy.Demand("auto", true, false, true) == 'U', "UU conflict");
        Require(SessionPolicy.Policy("auto", true, false, false, false) == 'A', "auto idle");
        Require(SessionPolicy.Policy("auto", true, false, false, true) == 'U', "UU migration");
        Require(!SessionPolicy.Busy(5, 5, 10, 300), "idle service");
        Require(SessionPolicy.Busy(5, 5, 10, 16394), "possible stream");
        Require(SessionPolicy.Busy(5, 7, 10, 10), "changed PID");
        Require(SessionPolicy.Busy(0, 0, 0, 0), "missing PID");
        Require(SessionPolicy.Busy(5, 5, 20, 10), "counter reset");
        Console.WriteLine("InfiniSession policy checks passed");
    }
}
