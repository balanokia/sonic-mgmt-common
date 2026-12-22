////////////////////////////////////////////////////////////////////////////////
//                                                                            //
//  Copyright 2026 Nokia.                                                     //
//                                                                            //
//  Licensed under the Apache License, Version 2.0 (the "License");           //
//  you may not use this file except in compliance with the License.          //
//  You may obtain a copy of the License at                                   //
//                                                                            //
//  http://www.apache.org/licenses/LICENSE-2.0                                //
//                                                                            //
//  Unless required by applicable law or agreed to in writing, software       //
//  distributed under the License is distributed on an "AS IS" BASIS,         //
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.  //
//  See the License for the specific language governing permissions and       //
//  limitations under the License.                                            //
//                                                                            //
////////////////////////////////////////////////////////////////////////////////

//go:build testapp
// +build testapp

package transformer

import (
	"reflect"
	"testing"

	"github.com/Azure/sonic-mgmt-common/translib/db"
	"github.com/Azure/sonic-mgmt-common/translib/ocbinds"
	"github.com/openconfig/ygot/ygot"
)

// tvEnumOf returns the YANG enum name held by a ygot enumeration field, or "" when the field
// is unset.
func tvEnumOf(field interface{}) string {
	return tvYangEnumName(reflect.ValueOf(field).Elem().Interface())
}

func tvNewInterface(t *testing.T, name string) *ocbinds.OpenconfigTopovalid_Topovalid_Interfaces_Interface {
	t.Helper()
	tv := &ocbinds.OpenconfigTopovalid_Topovalid{}
	ygot.BuildEmptyTree(tv)
	ifc, err := tvGetOrCreateInterface(tv.Interfaces, name)
	if err != nil {
		t.Fatalf("create interface: %v", err)
	}
	return ifc
}

func tvRequest(t *testing.T, oper Operation, uri string, build func(tv *ocbinds.OpenconfigTopovalid_Topovalid)) XfmrParams {
	t.Helper()
	dev := &ocbinds.Device{Topovalid: &ocbinds.OpenconfigTopovalid_Topovalid{}}
	ygot.BuildEmptyTree(dev.Topovalid)
	if build != nil {
		build(dev.Topovalid)
	}
	var root ygot.GoStruct = dev
	return XfmrParams{ygRoot: &root, oper: oper, uri: uri, requestUri: uri}
}

func TestTvParseScope(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		section   string
		ifName    string
		checkName string
	}{
		{name: "root", uri: "/openconfig-topovalid:topovalid", section: tvSecRoot},
		{name: "root with module prefix", uri: "/openconfig-topovalid:topovalid", section: tvSecRoot},
		{name: "settings", uri: "/openconfig-topovalid:topovalid/settings", section: tvSecSettings},
		{name: "settings leaf", uri: "/openconfig-topovalid:topovalid/settings/config/operating-mode", section: tvSecSettings},
		{name: "interfaces", uri: "/openconfig-topovalid:topovalid/interfaces", section: tvSecIfaces},
		{name: "keyed interface", uri: "/openconfig-topovalid:topovalid/interfaces/interface[name=Ethernet0]", section: tvSecIfaces, ifName: "Ethernet0"},
		{name: "interface name", uri: "/openconfig-topovalid:topovalid/interfaces/interface[name=Ethernet0]/name", section: tvSecIfName, ifName: "Ethernet0"},
		{name: "interface config", uri: "/openconfig-topovalid:topovalid/interfaces/interface[name=Ethernet0]/config", section: tvSecIfConfig, ifName: "Ethernet0"},
		{name: "interface state", uri: "/openconfig-topovalid:topovalid/interfaces/interface[name=Ethernet0]/state", section: tvSecIfState, ifName: "Ethernet0"},
		{name: "checks", uri: "/openconfig-topovalid:topovalid/interfaces/interface[name=Ethernet0]/checks", section: tvSecIfChecks, ifName: "Ethernet0"},
		{name: "keyed check", uri: "/openconfig-topovalid:topovalid/interfaces/interface[name=Ethernet0]/checks/check[name=chassis-id]", section: tvSecIfChecks, ifName: "Ethernet0", checkName: "chassis-id"},
		{name: "summary", uri: "/openconfig-topovalid:topovalid/summary", section: tvSecSummary},
		{name: "summary state", uri: "/openconfig-topovalid:topovalid/summary/state", section: tvSecSummary},
		{name: "summary state leaf", uri: "/openconfig-topovalid:topovalid/summary/state/topology-score", section: tvSecNode},
		{name: "counter leaf", uri: "/openconfig-topovalid:topovalid/summary/state/advised-actions-count", section: tvSecCounters},
		{name: "since leaf", uri: "/openconfig-topovalid:topovalid/summary/state/discontinuity-time", section: tvSecCounters},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tvParseScope(tc.uri)
			if got.section != tc.section || got.ifName != tc.ifName || got.checkName != tc.checkName {
				t.Fatalf("tvParseScope(%q) = %+v, want section=%q if=%q check=%q",
					tc.uri, got, tc.section, tc.ifName, tc.checkName)
			}
		})
	}
}

func TestTvNormalizePath(t *testing.T) {
	want := TV_ROOT + "/settings/config"
	for _, in := range []string{
		"/openconfig-topovalid:topovalid/settings/config",
		"/openconfig-topovalid:topovalid/settings/config",
		"/openconfig-topovalid:topovalid/settings/config",
	} {
		if got := tvNormalizePath(in); got != want {
			t.Fatalf("tvNormalizePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTvScopeWants(t *testing.T) {
	root := tvScope{section: tvSecRoot}
	if !root.wantSettings() || !root.wantInterfaces() || !root.wantNode() || !root.wantCounters() ||
		!root.wantIfConfig() || !root.wantIfState() || !root.wantIfChecks() {
		t.Fatal("root scope must read everything")
	}
	node := tvScope{section: tvSecNode}
	if !node.wantNode() || node.wantCounters() || node.wantInterfaces() || node.wantSettings() {
		t.Fatal("a STATE_DB summary leaf must read the node row only")
	}
	counters := tvScope{section: tvSecCounters}
	if counters.wantNode() || !counters.wantCounters() {
		t.Fatal("a counter leaf must read COUNTERS_DB only")
	}
	cfg := tvScope{section: tvSecIfConfig}
	if !cfg.wantInterfaces() || !cfg.wantIfConfig() || cfg.wantIfState() || cfg.wantIfChecks() {
		t.Fatal("interface config must read CONFIG_DB only")
	}
}

func TestTvSettingsFields(t *testing.T) {
	mk := func(mode string, ack *bool) *ocbinds.OpenconfigTopovalid_Topovalid_Settings {
		st := &ocbinds.OpenconfigTopovalid_Topovalid_Settings{Config: &ocbinds.OpenconfigTopovalid_Topovalid_Settings_Config{}}
		tvSetEnum(&st.Config.OperatingMode, mode)
		st.Config.OperatorOverrideAcknowledged = ack
		return st
	}
	yes, no := true, false
	t.Run("advisory withdraws the acknowledgement", func(t *testing.T) {
		got, err := tvSettingsFields(mk("advisory", nil))
		if err != nil || !reflect.DeepEqual(got, map[string]string{"mode": "advisory", "override_ack": "false"}) {
			t.Fatalf("got %v, %v", got, err)
		}
	})
	t.Run("operator-override with acknowledgement", func(t *testing.T) {
		got, err := tvSettingsFields(mk("operator-override", &yes))
		if err != nil || !reflect.DeepEqual(got, map[string]string{"mode": "operator-override", "override_ack": "true"}) {
			t.Fatalf("got %v, %v", got, err)
		}
	})
	t.Run("operator-override without acknowledgement writes the mode only", func(t *testing.T) {
		got, err := tvSettingsFields(mk("operator-override", nil))
		if err != nil || !reflect.DeepEqual(got, map[string]string{"mode": "operator-override"}) {
			t.Fatalf("got %v, %v", got, err)
		}
	})
	t.Run("operator-override with explicit false is refused", func(t *testing.T) {
		if got, err := tvSettingsFields(mk("operator-override", &no)); err == nil {
			t.Fatalf("expected an error, got %v", got)
		}
	})
	t.Run("acknowledgement alone", func(t *testing.T) {
		got, err := tvSettingsFields(mk("", &yes))
		if err != nil || !reflect.DeepEqual(got, map[string]string{"override_ack": "true"}) {
			t.Fatalf("got %v, %v", got, err)
		}
	})
	t.Run("nothing in the request", func(t *testing.T) {
		if got, err := tvSettingsFields(nil); got != nil || err != nil {
			t.Fatalf("got %v, %v", got, err)
		}
	})
}

func TestTvIntentFields(t *testing.T) {
	c := &ocbinds.OpenconfigTopovalid_Topovalid_Interfaces_Interface_Config{}
	id := "52:54:00:12:34:02"
	c.ExpectedChassisId = &id
	tvSetEnum(&c.ExpectedChassisIdSubtype, "mac-address")
	got := tvIntentFields(c)
	want := map[string]string{"peer_chassis_id": id, "peer_chassis_id_subtype": "mac-address"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := tvIntentFields(&ocbinds.OpenconfigTopovalid_Topovalid_Interfaces_Interface_Config{}); len(got) != 0 {
		t.Fatalf("an empty config must map to no field: %v", got)
	}
}

func TestTvFieldsDelete(t *testing.T) {
	row := func(kv ...string) db.Value {
		v := db.Value{Field: map[string]string{}}
		for i := 0; i+1 < len(kv); i += 2 {
			v.Field[kv[i]] = kv[i+1]
		}
		return v
	}
	both := []string{TV_FIELD_CHASSIS, TV_FIELD_SUBTYPE}

	t.Run("row holds only the expectation: remove the row", func(t *testing.T) {
		v, ok := tvFieldsDelete(row("peer_chassis_id", "x", "peer_chassis_id_subtype", "local"), both...)
		if !ok || len(v.Field) != 0 {
			t.Fatalf("want an empty value (row delete), got %v ok=%v", v, ok)
		}
	})
	t.Run("a NULL placeholder does not keep the row", func(t *testing.T) {
		v, ok := tvFieldsDelete(row("NULL", "NULL", "peer_chassis_id", "x"), both...)
		if !ok || len(v.Field) != 0 {
			t.Fatalf("want a row delete, got %v ok=%v", v, ok)
		}
	})
	t.Run("row holds other intent: remove two fields only", func(t *testing.T) {
		v, ok := tvFieldsDelete(row("peer_chassis_id", "x", "peer_port_id", "Ethernet0"), both...)
		if !ok || !reflect.DeepEqual(v.Field, map[string]string{"peer_chassis_id": ""}) {
			t.Fatalf("got %v ok=%v", v, ok)
		}
	})
	t.Run("nothing to remove must never become a row delete", func(t *testing.T) {
		if v, ok := tvFieldsDelete(row("peer_port_id", "Ethernet0"), both...); ok || len(v.Field) != 0 {
			t.Fatalf("got %v ok=%v", v, ok)
		}
	})
	t.Run("row does not exist", func(t *testing.T) {
		if _, ok := tvFieldsDelete(db.Value{}, both...); ok {
			t.Fatal("DELETE of an absent row must be a no-op")
		}
	})
}

func TestTvEffectiveMode(t *testing.T) {
	tests := []struct {
		name     string
		row      map[string]string
		wantMode string
		wantAck  bool
	}{
		{"empty row", map[string]string{}, "monitor", false},
		{"monitor", map[string]string{"mode": "monitor"}, "monitor", false},
		{"advisory", map[string]string{"mode": "advisory", "override_ack": "false"}, "advisory", false},
		{"override acknowledged", map[string]string{"mode": "operator-override", "override_ack": "true"}, "operator-override", true},
		{"override not acknowledged runs as advisory", map[string]string{"mode": "operator-override"}, "advisory", false},
		{"unknown value runs as monitor", map[string]string{"mode": "enforce"}, "monitor", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mode, ack := tvEffectiveMode(db.Value{Field: tc.row})
			if mode != tc.wantMode || ack != tc.wantAck {
				t.Fatalf("got %s %v, want %s %v", mode, ack, tc.wantMode, tc.wantAck)
			}
		})
	}
}

func TestTvFillSettings(t *testing.T) {
	st := &ocbinds.OpenconfigTopovalid_Topovalid_Settings{}
	ygot.BuildEmptyTree(st)
	row := db.Value{Field: map[string]string{"mode": "operator-override"}}
	tvFillSettingsConfig(st.Config, row)
	tvFillSettingsState(st.State, row)
	if got := tvEnumOf(&st.Config.OperatingMode); got != "operator-override" {
		t.Fatalf("config shows what was configured: %q", got)
	}
	if st.Config.OperatorOverrideAcknowledged != nil {
		t.Fatal("config must not invent a value that is not in CONFIG_DB")
	}
	if got := tvEnumOf(&st.State.OperatingMode); got != "advisory" {
		t.Fatalf("state shows the mode in effect: %q", got)
	}
	if st.State.OperatorOverrideAcknowledged == nil || *st.State.OperatorOverrideAcknowledged {
		t.Fatalf("acknowledgement in effect: %v", st.State.OperatorOverrideAcknowledged)
	}
}

func TestTvFillInterfaceConfig(t *testing.T) {
	ifc := tvNewInterface(t, "Ethernet0")
	tvFillInterfaceConfig(ifc.Config, "Ethernet0", db.Value{Field: map[string]string{
		"peer_chassis_id": "52:54:00:12:34:02", "peer_chassis_id_subtype": "4", "peer_port_id": "Ethernet0",
	}})
	if ifc.Config.Name == nil || *ifc.Config.Name != "Ethernet0" {
		t.Fatalf("name: %v", ifc.Config.Name)
	}
	if ifc.Config.ExpectedChassisId == nil || *ifc.Config.ExpectedChassisId != "52:54:00:12:34:02" {
		t.Fatalf("expected-chassis-id: %v", ifc.Config.ExpectedChassisId)
	}
	if got := tvEnumOf(&ifc.Config.ExpectedChassisIdSubtype); got != "mac-address" {
		t.Fatalf("a numeric subtype is shown by name: %q", got)
	}
}

func TestTvFillInterfaceState(t *testing.T) {
	ifc := tvNewInterface(t, "Ethernet4")
	row := db.Value{Field: map[string]string{
		"status": "NO_NEIGHBOR", "failed_checks": "chassis_id,port_id,swap_detect",
		"mitigation_state": "PROBING", "last_change": "1764500000",
	}}
	intent := db.Value{Field: map[string]string{
		"canonical": `{"peer_chassis_id": "52:54:00:12:34:02", "peer_chassis_id_subtype": 4}`,
	}}
	tvFillInterfaceState(ifc.State, "Ethernet4", row, intent)
	st := ifc.State
	if st.Name == nil || *st.Name != "Ethernet4" {
		t.Fatalf("name: %v", st.Name)
	}
	if st.ExpectedChassisId == nil || *st.ExpectedChassisId != "52:54:00:12:34:02" {
		t.Fatalf("expected value in effect: %v", st.ExpectedChassisId)
	}
	if got := tvEnumOf(&st.ExpectedChassisIdSubtype); got != "mac-address" {
		t.Fatalf("subtype in effect: %q", got)
	}
	if got := tvEnumOf(&st.Verdict); got != "no-neighbor" {
		t.Fatalf("verdict: %q", got)
	}
	if len(st.FailedCheck) != 1 || tvYangEnumName(st.FailedCheck[0]) != "chassis-id" {
		t.Fatalf("only the checks that the model has are listed: %v", st.FailedCheck)
	}
	if got := tvEnumOf(&st.MitigationState); got != "held" {
		t.Fatalf("PROBING is part of a hold: %q", got)
	}
	if st.LastChange == nil || *st.LastChange != "2025-11-30T10:53:20Z" {
		t.Fatalf("last-change: %v", st.LastChange)
	}
}

func TestTvFillInterfaceState_emptyRowLeavesLeavesUnset(t *testing.T) {
	ifc := tvNewInterface(t, "Ethernet4")
	tvFillInterfaceState(ifc.State, "Ethernet4", db.Value{}, db.Value{})
	st := ifc.State
	if st.ExpectedChassisId != nil || st.LastChange != nil || len(st.FailedCheck) != 0 ||
		tvEnumOf(&st.Verdict) != "" || tvEnumOf(&st.MitigationState) != "" {
		t.Fatalf("an empty row must leave every leaf unset: %+v", st)
	}
}

func TestTvMitigationName(t *testing.T) {
	want := map[string]string{
		"IDLE": "idle", "PENDING": "pending", "OBSERVED": "observed",
		"ADVISED": "alarmed", "ESCALATED": "alarmed",
		"HOLDING": "held", "HELD": "held", "PROBING": "held",
		"": "", "SOMETHING": "", "ALARMED": "", // ALARMED was removed (D.14)
	}
	for in, out := range want {
		if got := tvMitigationName(in); got != out {
			t.Fatalf("tvMitigationName(%q) = %q, want %q", in, got, out)
		}
	}
}

func TestTvChassisSubtype(t *testing.T) {
	for in, out := range map[string]string{
		"1": "chassis-component", "4": "mac-address", "7": "local",
		"mac-address": "mac-address", "interface-name": "interface-name",
		"0": "", "8": "", "mac": "", "": "",
	} {
		if got := tvChassisSubtype(in); got != out {
			t.Fatalf("tvChassisSubtype(%q) = %q, want %q", in, got, out)
		}
	}
}

func TestTvTime(t *testing.T) {
	if got := tvTime("1764500000"); got == nil || *got != "2025-11-30T10:53:20Z" {
		t.Fatalf("got %v", got)
	}
	for _, bad := range []string{"", "x", "0", "-5"} {
		if got := tvTime(bad); got != nil {
			t.Fatalf("tvTime(%q) = %v, want nil", bad, *got)
		}
	}
}

func TestTvFillChecks(t *testing.T) {
	ifc := tvNewInterface(t, "Ethernet4")
	row := db.Value{Field: map[string]string{
		"adjacency.chassis_id":     "FAIL",
		"adjacency.chassis_id.exp": "52:54:00:12:34:02",
		"adjacency.chassis_id.obs": "aa:bb:cc:dd:ee:ff",
		"adjacency.port_id":        "PASS", // not in the model
	}}
	if err := tvFillChecks(ifc.Checks, row, ""); err != nil {
		t.Fatal(err)
	}
	if len(ifc.Checks.Check) != 1 {
		t.Fatalf("one check in the model: %v", ifc.Checks.Check)
	}
	for key, chk := range ifc.Checks.Check {
		if tvYangEnumName(key) != "chassis-id" || tvYangEnumName(chk.State.Name) != "chassis-id" {
			t.Fatalf("name: %v %v", key, chk.State.Name)
		}
		if got := tvEnumOf(&chk.State.Result); got != "fail" {
			t.Fatalf("result: %q", got)
		}
		if chk.State.ExpectedValue == nil || *chk.State.ExpectedValue != "52:54:00:12:34:02" ||
			chk.State.ObservedValue == nil || *chk.State.ObservedValue != "aa:bb:cc:dd:ee:ff" {
			t.Fatalf("values: %v %v", chk.State.ExpectedValue, chk.State.ObservedValue)
		}
	}

	t.Run("another check name filters it out", func(t *testing.T) {
		other := tvNewInterface(t, "Ethernet8")
		if err := tvFillChecks(other.Checks, row, "port-id"); err != nil || len(other.Checks.Check) != 0 {
			t.Fatalf("err=%v checks=%v", err, other.Checks.Check)
		}
	})
	t.Run("no result stored", func(t *testing.T) {
		other := tvNewInterface(t, "Ethernet8")
		if err := tvFillChecks(other.Checks, db.Value{}, ""); err != nil || len(other.Checks.Check) != 0 {
			t.Fatalf("err=%v checks=%v", err, other.Checks.Check)
		}
	})
	t.Run("a pass has no values", func(t *testing.T) {
		other := tvNewInterface(t, "Ethernet8")
		if err := tvFillChecks(other.Checks, db.Value{Field: map[string]string{"adjacency.chassis_id": "PASS"}}, ""); err != nil {
			t.Fatal(err)
		}
		for _, chk := range other.Checks.Check {
			if chk.State.ExpectedValue != nil || chk.State.ObservedValue != nil {
				t.Fatalf("expected and observed are present only for fail or unknown: %+v", chk.State)
			}
		}
	})
}

func TestTvFillSummary(t *testing.T) {
	sum := &ocbinds.OpenconfigTopovalid_Topovalid_Summary{}
	ygot.BuildEmptyTree(sum)
	tvFillSummaryNode(sum.State, db.Value{Field: map[string]string{
		"topology_score": "83.3", "admission": "quarantine", "n_mismatch": "2",
	}})
	tvFillSummaryCounters(sum.State, db.Value{Field: map[string]string{
		"advised_actions": "5", "assured_actions": "0", "since": "1764500000",
	}})
	st := sum.State
	if st.TopologyScore == nil || *st.TopologyScore != 83.3 {
		t.Fatalf("score: %v", st.TopologyScore)
	}
	if got := tvEnumOf(&st.AdmissionRecommendation); got != "quarantine" {
		t.Fatalf("admission: %q", got)
	}
	if st.MismatchPortCount == nil || *st.MismatchPortCount != 2 {
		t.Fatalf("mismatch-port-count: %v", st.MismatchPortCount)
	}
	if st.AdvisedActionsCount == nil || *st.AdvisedActionsCount != 5 ||
		st.AssuredActionsCount == nil || *st.AssuredActionsCount != 0 {
		t.Fatalf("counters: %v %v", st.AdvisedActionsCount, st.AssuredActionsCount)
	}
	if st.DiscontinuityTime == nil || *st.DiscontinuityTime != "2025-11-30T10:53:20Z" {
		t.Fatalf("discontinuity-time: %v", st.DiscontinuityTime)
	}
}

func TestTvFillSummary_emptyRows(t *testing.T) {
	sum := &ocbinds.OpenconfigTopovalid_Topovalid_Summary{}
	ygot.BuildEmptyTree(sum)
	tvFillSummaryNode(sum.State, db.Value{})
	tvFillSummaryCounters(sum.State, db.Value{})
	st := sum.State
	if st.TopologyScore != nil || st.MismatchPortCount != nil || st.AdvisedActionsCount != nil ||
		st.AssuredActionsCount != nil || st.DiscontinuityTime != nil || tvEnumOf(&st.AdmissionRecommendation) != "" {
		t.Fatalf("empty rows must leave every leaf unset: %+v", st)
	}
}

func TestTvSetEnum_rejectsBadTargets(t *testing.T) {
	var notEnum int64
	if tvSetEnum(&notEnum, "x") {
		t.Fatal("non-enum target must be rejected")
	}
	if tvSetEnum(nil, "x") {
		t.Fatal("nil target must be rejected")
	}
	var mode ocbinds.E_OpenconfigTopovalid_OperatingMode
	if tvSetEnum(&mode, "enforce") || mode != 0 {
		t.Fatal("a name that is not in the model must leave the field unset")
	}
	if !tvSetEnum(&mode, "operator-override") || tvYangEnumName(mode) != "operator-override" {
		t.Fatal("a name in the model must round-trip")
	}
}

func TestSubscribe_topovalid(t *testing.T) {
	base := "/openconfig-topovalid:topovalid"
	tests := []struct {
		name      string
		uri       string
		dbNum     db.DBNum
		table     string
		key       string
		sample    bool
		wantCache bool
	}{
		{name: "settings", uri: base + "/settings", dbNum: db.ConfigDB, table: TV_CONFIG_TABLE, key: TV_CONFIG_KEY},
		{name: "interface config", uri: base + "/interfaces/interface[name=Ethernet0]/config", dbNum: db.ConfigDB, table: TV_INTENT_TABLE, key: "Ethernet0"},
		{name: "interface config wildcard", uri: base + "/interfaces/interface/config", dbNum: db.ConfigDB, table: TV_INTENT_TABLE, key: "*"},
		{name: "interfaces wildcard", uri: base + "/interfaces/interface", dbNum: db.StateDB, table: TV_VALIDATION_TABLE, key: "*"},
		{name: "interface state", uri: base + "/interfaces/interface[name=Ethernet0]/state", dbNum: db.StateDB, table: TV_VALIDATION_TABLE, key: "Ethernet0"},
		{name: "checks", uri: base + "/interfaces/interface[name=Ethernet0]/checks", dbNum: db.StateDB, table: TV_VALIDATION_TABLE, key: "Ethernet0"},
		{name: "summary", uri: base + "/summary/state", dbNum: db.StateDB, table: TV_NODE_TABLE, key: TV_NODE_KEY},
		{name: "score leaf", uri: base + "/summary/state/topology-score", dbNum: db.StateDB, table: TV_NODE_TABLE, key: TV_NODE_KEY},
		{name: "advised counter", uri: base + "/summary/state/advised-actions-count", dbNum: db.CountersDB, table: TV_COUNTERS_TABLE, key: TV_COUNTERS_KEY, sample: true, wantCache: true},
		{name: "assured counter", uri: base + "/summary/state/assured-actions-count", dbNum: db.CountersDB, table: TV_COUNTERS_TABLE, key: TV_COUNTERS_KEY, sample: true, wantCache: true},
		{name: "discontinuity time", uri: base + "/summary/state/discontinuity-time", dbNum: db.CountersDB, table: TV_COUNTERS_TABLE, key: TV_COUNTERS_KEY, sample: true, wantCache: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Subscribe_topovalid_xfmr(XfmrSubscInParams{uri: tc.uri, subscProc: TRANSLATE_SUBSCRIBE})
			if err != nil {
				t.Fatalf("subscribe failed: %v", err)
			}
			if out.isVirtualTbl {
				t.Fatalf("path must map to a table: %v", out.dbDataMap)
			}
			if _, ok := out.dbDataMap[tc.dbNum][tc.table][tc.key]; !ok {
				t.Fatalf("missing %v %s[%s]: %v", tc.dbNum, tc.table, tc.key, out.dbDataMap)
			}
			if out.nOpts == nil {
				t.Fatal("notification options not set")
			}
			if tc.sample && (out.nOpts.pType != Sample || out.nOpts.mInterval != tvCountersSampleInterval) {
				t.Fatalf("counters must be SAMPLE %ds: %+v", tvCountersSampleInterval, out.nOpts)
			}
			if !tc.sample && out.nOpts.pType != OnChange {
				t.Fatalf("expected ON_CHANGE: %+v", out.nOpts)
			}
			if out.needCache != tc.wantCache {
				t.Fatalf("needCache=%v, want %v", out.needCache, tc.wantCache)
			}
		})
	}

	t.Run("translate exists", func(t *testing.T) {
		out, err := Subscribe_topovalid_xfmr(XfmrSubscInParams{uri: base, subscProc: TRANSLATE_EXISTS})
		if err != nil {
			t.Fatal(err)
		}
		if !out.isVirtualTbl || len(out.dbDataMap) != 0 {
			t.Fatalf("TRANSLATE_EXISTS must be virtual with no DB map: %+v", out)
		}
	})
}

func TestYangToDb_topovalid_readOnlyPaths(t *testing.T) {
	base := "/openconfig-topovalid:topovalid"
	for _, uri := range []string{
		base + "/settings/state",
		base + "/interfaces/interface[name=Ethernet0]/state",
		base + "/interfaces/interface[name=Ethernet0]/checks",
		base + "/summary/state/advised-actions-count",
		base + "/summary",
	} {
		for _, oper := range []Operation{UPDATE, REPLACE, DELETE} {
			out, err := YangToDb_topovalid_xfmr(tvRequest(t, oper, uri, nil))
			if err == nil || out != nil {
				t.Fatalf("%s %v must be rejected, got %v, %v", uri, oper, out, err)
			}
		}
	}
}

func TestYangToDb_topovalid_setSettings(t *testing.T) {
	uri := "/openconfig-topovalid:topovalid/settings/config"
	out, err := YangToDb_topovalid_xfmr(tvRequest(t, UPDATE, uri, func(tv *ocbinds.OpenconfigTopovalid_Topovalid) {
		tvSetEnum(&tv.Settings.Config.OperatingMode, "advisory")
	}))
	if err != nil {
		t.Fatal(err)
	}
	got := out[TV_CONFIG_TABLE][TV_CONFIG_KEY].Field
	if !reflect.DeepEqual(got, map[string]string{"mode": "advisory", "override_ack": "false"}) {
		t.Fatalf("got %v", got)
	}
	if _, ok := out[TV_INTENT_TABLE]; ok {
		t.Fatal("a settings request must not touch TOPOLOGY_INTENT")
	}
}

func TestYangToDb_topovalid_setInterface(t *testing.T) {
	uri := "/openconfig-topovalid:topovalid/interfaces/interface[name=Ethernet4]/config"
	out, err := YangToDb_topovalid_xfmr(tvRequest(t, UPDATE, uri, func(tv *ocbinds.OpenconfigTopovalid_Topovalid) {
		ifc, err := tv.Interfaces.NewInterface("Ethernet4")
		if err != nil {
			t.Fatal(err)
		}
		ygot.BuildEmptyTree(ifc)
		id := "52:54:00:12:34:02"
		ifc.Config.ExpectedChassisId = &id
		tvSetEnum(&ifc.Config.ExpectedChassisIdSubtype, "mac-address")
	}))
	if err != nil {
		t.Fatal(err)
	}
	got := out[TV_INTENT_TABLE]["Ethernet4"].Field
	want := map[string]string{"peer_chassis_id": "52:54:00:12:34:02", "peer_chassis_id_subtype": "mac-address"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, ok := out[TV_CONFIG_TABLE]; ok {
		t.Fatal("an interface request must not touch TOPOVALID_CONFIG")
	}
}

func TestYangToDb_topovalid_refusesOverrideWithoutAck(t *testing.T) {
	uri := "/openconfig-topovalid:topovalid/settings/config"
	no := false
	out, err := YangToDb_topovalid_xfmr(tvRequest(t, UPDATE, uri, func(tv *ocbinds.OpenconfigTopovalid_Topovalid) {
		tvSetEnum(&tv.Settings.Config.OperatingMode, "operator-override")
		tv.Settings.Config.OperatorOverrideAcknowledged = &no
	}))
	if err == nil || out != nil {
		t.Fatalf("expected a refusal, got %v, %v", out, err)
	}
}

func TestYangToDb_topovalid_deleteNeedsAKnownPath(t *testing.T) {
	out, err := YangToDb_topovalid_xfmr(tvRequest(t, DELETE, "/openconfig-topovalid:topovalid/interfaces/interface[name=Ethernet4]/config/other", nil))
	if err == nil || out != nil {
		t.Fatalf("an unknown leaf must be rejected, got %v, %v", out, err)
	}
	// a DELETE with no database handle is a no-op, not a failure and not a row delete
	out, err = YangToDb_topovalid_xfmr(tvRequest(t, DELETE, "/openconfig-topovalid:topovalid/interfaces/interface[name=Ethernet4]/config", nil))
	if err != nil || len(out) != 0 {
		t.Fatalf("got %v, %v", out, err)
	}
}

func TestDbToYangPath_topovalid_path_xfmr(t *testing.T) {
	t.Run("interface keyed tables", func(t *testing.T) {
		for _, tbl := range []string{TV_VALIDATION_TABLE, TV_INTENT_TABLE} {
			params := XfmrDbToYgPathParams{tblName: tbl, tblKeyComp: []string{"Ethernet2"}, ygPathKeys: map[string]string{}}
			if err := DbToYangPath_topovalid_path_xfmr(params); err != nil {
				t.Fatalf("%s: %v", tbl, err)
			}
			if params.ygPathKeys[TV_INTERFACE+"/name"] != "Ethernet2" {
				t.Fatalf("%s: name key: %v", tbl, params.ygPathKeys)
			}
		}
	})
	t.Run("tables without a list key", func(t *testing.T) {
		for _, tbl := range []string{TV_NODE_TABLE, TV_COUNTERS_TABLE, TV_CONFIG_TABLE} {
			params := XfmrDbToYgPathParams{tblName: tbl, tblKeyComp: []string{"x"}, ygPathKeys: map[string]string{}}
			if err := DbToYangPath_topovalid_path_xfmr(params); err != nil || len(params.ygPathKeys) != 0 {
				t.Fatalf("%s: err=%v keys=%v", tbl, err, params.ygPathKeys)
			}
		}
	})
	t.Run("errors", func(t *testing.T) {
		bad := []XfmrDbToYgPathParams{
			{tblName: TV_VALIDATION_TABLE, ygPathKeys: map[string]string{}},
			{tblName: TV_INTENT_TABLE, tblKeyComp: []string{""}, ygPathKeys: map[string]string{}},
			{tblName: "LLDP_ENTRY_TABLE", tblKeyComp: []string{"Ethernet2"}, ygPathKeys: map[string]string{}},
		}
		for _, params := range bad {
			if err := DbToYangPath_topovalid_path_xfmr(params); err == nil {
				t.Fatalf("expected error for %+v", params)
			}
		}
	})
}

func TestTvPopulate_nilContainer(t *testing.T) {
	if err := tvPopulate(nil, nil, nil, nil, tvScope{section: tvSecRoot}); err == nil {
		t.Fatal("expected error for nil container")
	}
}

func TestTvPopulate_noDatabase(t *testing.T) {
	tv := &ocbinds.OpenconfigTopovalid_Topovalid{}
	ygot.BuildEmptyTree(tv)
	if err := tvPopulate(tv, nil, nil, nil, tvScope{section: tvSecRoot}); err != nil {
		t.Fatalf("closed DB handles must yield an empty tree, got %v", err)
	}
	if len(tv.Interfaces.Interface) != 0 {
		t.Fatalf("no ports expected: %v", tv.Interfaces.Interface)
	}
	if got := tvEnumOf(&tv.Settings.State.OperatingMode); got != "monitor" {
		t.Fatalf("with nothing configured the mode in effect is monitor, got %q", got)
	}
}
