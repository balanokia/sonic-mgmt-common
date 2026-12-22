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

package transformer

// Subtree transformer for openconfig-topovalid.
//
// Model:  /openconfig-topovalid:topovalid
//
// Configuration (SET, DELETE, GET of the config containers), CONFIG_DB:
//
//	TOPOVALID_CONFIG|global      settings/config   mode <- operating-mode,
//	                                               override_ack <- operator-override-acknowledged
//	TOPOLOGY_INTENT|<port>       interface/config  peer_chassis_id, peer_chassis_id_subtype
//
// State (GET, subscribe), read only:
//
//	STATE_DB    TOPOLOGY_VALIDATION_TABLE|<port>   verdict, failed checks, mitigation state, checks
//	STATE_DB    TOPOVALID_INTENT_STATE|<port>      expected values in effect (profile applied)
//	STATE_DB    TOPOVALID_NODE|summary             topology-score, admission, mismatch count
//	COUNTERS_DB TOPOVALID_COUNTERS:node            advised and assured action counters, since
//	CONFIG_DB   TOPOVALID_CONFIG|global            settings/state (the mode in effect)
//
// The transformer never writes a table that the topovalid daemons own. The daemons never
// write CONFIG_DB intent. Every write below is ordinary operator intent, validated by CVL
// against sonic-topovalid.yang exactly like a write from `config topovalid ...`.
//
// SET is a merge on the leaves that the request carries (a PUT on a config container
// behaves like a PATCH). DELETE removes the named leaves; a TOPOLOGY_INTENT row is
// removed only when no other field is left, so intent entered with the CLI (peer port,
// attributes, profile) is never lost by an NBI delete.
//
// The model compares the chassis ID only. It has room for other match fields.

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/sonic-mgmt-common/translib/db"
	"github.com/Azure/sonic-mgmt-common/translib/ocbinds"
	"github.com/Azure/sonic-mgmt-common/translib/tlerr"
	log "github.com/golang/glog"
	"github.com/openconfig/ygot/ygot"
)

const (
	TV_CONFIG_TABLE       = "TOPOVALID_CONFIG"
	TV_CONFIG_KEY         = "global"
	TV_INTENT_TABLE       = "TOPOLOGY_INTENT"
	TV_VALIDATION_TABLE   = "TOPOLOGY_VALIDATION_TABLE"
	TV_INTENT_STATE_TABLE = "TOPOVALID_INTENT_STATE"
	TV_NODE_TABLE         = "TOPOVALID_NODE"
	TV_NODE_KEY           = "summary"
	TV_COUNTERS_TABLE     = "TOPOVALID_COUNTERS"
	TV_COUNTERS_KEY       = "node"

	TV_FIELD_MODE      = "mode"
	TV_FIELD_ACK       = "override_ack"
	TV_FIELD_CHASSIS   = "peer_chassis_id"
	TV_FIELD_SUBTYPE   = "peer_chassis_id_subtype"
	TV_CHECK_CHASSIS   = "chassis-id"
	TV_DBFIELD_CHASSIS = "adjacency.chassis_id"

	TV_ROOT      = "/openconfig-topovalid:topovalid"
	TV_INTERFACE = TV_ROOT + "/interfaces/interface"

	tvCountersSampleInterval = 30
)

// Request scope. A subtree transformer is invoked for any URI at or below /topovalid;
// the section limits how much is read and filled.
const (
	tvSecRoot     = "root"     // /topovalid
	tvSecSettings = "settings" // .../settings[/config|/state]
	tvSecIfaces   = "ifaces"   // .../interfaces[/interface]
	tvSecIfName   = "ifname"   // .../interface/name
	tvSecIfConfig = "ifconfig" // .../interface/config
	tvSecIfState  = "ifstate"  // .../interface/state
	tvSecIfChecks = "ifchecks" // .../interface/checks
	tvSecSummary  = "summary"  // .../summary[/state]
	tvSecNode     = "node"     // .../summary/state/<leaf from STATE_DB>
	tvSecCounters = "counters" // .../summary/state/<leaf from COUNTERS_DB>
)

// summary leaves that come from COUNTERS_DB; every other summary leaf comes from STATE_DB
var tvCounterLeaves = map[string]bool{
	"advised-actions-count": true,
	"assured-actions-count": true,
	"discontinuity-time":    true,
}

type tvScope struct {
	ifName    string
	checkName string
	section   string
}

func (s tvScope) wantSettings() bool {
	return s.section == tvSecRoot || s.section == tvSecSettings
}

func (s tvScope) wantInterfaces() bool {
	switch s.section {
	case tvSecRoot, tvSecIfaces, tvSecIfName, tvSecIfConfig, tvSecIfState, tvSecIfChecks:
		return true
	}
	return false
}

func (s tvScope) wantIfConfig() bool {
	return s.section == tvSecRoot || s.section == tvSecIfaces || s.section == tvSecIfConfig
}

func (s tvScope) wantIfState() bool {
	return s.section == tvSecRoot || s.section == tvSecIfaces || s.section == tvSecIfState
}

func (s tvScope) wantIfChecks() bool {
	return s.section == tvSecRoot || s.section == tvSecIfaces || s.section == tvSecIfChecks
}

func (s tvScope) wantNode() bool {
	return s.section == tvSecRoot || s.section == tvSecSummary || s.section == tvSecNode
}

func (s tvScope) wantCounters() bool {
	return s.section == tvSecRoot || s.section == tvSecSummary || s.section == tvSecCounters
}

func tvPathSegments(path string) []string {
	var segs []string
	for _, seg := range strings.Split(path, "/") {
		if seg == "" {
			continue
		}
		if i := strings.Index(seg, ":"); i >= 0 {
			seg = seg[i+1:]
		}
		segs = append(segs, seg)
	}
	return segs
}

// tvNormalizePath removes the module prefix of every element except the first, so that
// a request that qualifies nested elements with the module name compares equal to TV_ROOT.
func tvNormalizePath(path string) string {
	var out []string
	for _, seg := range strings.Split(path, "/") {
		if seg == "" {
			continue
		}
		if len(out) > 0 {
			if j := strings.Index(seg, ":"); j >= 0 {
				seg = seg[j+1:]
			}
		}
		out = append(out, seg)
	}
	return "/" + strings.Join(out, "/")
}

// tvRoot returns the /topovalid container of the request tree. With create set it is
// created when absent.
func tvRoot(s *ygot.GoStruct, create bool) *ocbinds.OpenconfigTopovalid_Topovalid {
	if s == nil {
		return nil
	}
	dev, ok := (*s).(*ocbinds.Device)
	if !ok || dev == nil {
		return nil
	}
	if dev.Topovalid == nil && create {
		dev.Topovalid = &ocbinds.OpenconfigTopovalid_Topovalid{}
	}
	return dev.Topovalid
}

func tvParseScope(uri string) tvScope {
	pathInfo := NewPathInfo(uri)
	sc := tvScope{
		ifName:    pathInfo.Var("name"),
		checkName: pathInfo.Var("name#2"),
		section:   tvSecRoot,
	}
	segs := tvPathSegments(pathInfo.Path)
	idx := -1
	for i, seg := range segs {
		if seg == "topovalid" {
			idx = i
			break
		}
	}
	if idx < 0 {
		return sc
	}
	rest := segs[idx+1:]
	if len(rest) == 0 {
		return sc
	}
	switch rest[0] {
	case "settings":
		sc.section = tvSecSettings
	case "interfaces":
		sc.section = tvSecIfaces
		if len(rest) > 2 {
			switch rest[2] {
			case "name":
				sc.section = tvSecIfName
			case "config":
				sc.section = tvSecIfConfig
			case "state":
				sc.section = tvSecIfState
			case "checks":
				sc.section = tvSecIfChecks
			}
		}
	case "summary":
		sc.section = tvSecSummary
		if len(rest) > 2 {
			if tvCounterLeaves[rest[2]] {
				sc.section = tvSecCounters
			} else {
				sc.section = tvSecNode
			}
		}
	}
	return sc
}

func init() {
	XlateFuncBind("DbToYang_topovalid_xfmr", DbToYang_topovalid_xfmr)
	XlateFuncBind("YangToDb_topovalid_xfmr", YangToDb_topovalid_xfmr)
	XlateFuncBind("Subscribe_topovalid_xfmr", Subscribe_topovalid_xfmr)
	XlateFuncBind("DbToYangPath_topovalid_path_xfmr", DbToYangPath_topovalid_path_xfmr)
}

// --- GET ---------------------------------------------------------------------

var DbToYang_topovalid_xfmr SubTreeXfmrDbToYang = func(inParams XfmrParams) error {
	tv := tvRoot(inParams.ygRoot, true)
	if tv == nil {
		return fmt.Errorf("topovalid root is not available")
	}
	ygot.BuildEmptyTree(tv)
	return tvPopulate(tv, inParams.dbs[db.ConfigDB], inParams.dbs[db.StateDB],
		inParams.dbs[db.CountersDB], tvParseScope(inParams.uri))
}

// --- SET and DELETE ----------------------------------------------------------

// tvReadOnlyTail lists the path elements below which nothing can be written.
var tvReadOnlyTail = []string{"/state", "/checks", "/summary"}

func tvIsReadOnly(path string) bool {
	for _, tail := range tvReadOnlyTail {
		if strings.HasSuffix(path, tail) || strings.Contains(path, tail+"/") {
			return true
		}
	}
	return false
}

var YangToDb_topovalid_xfmr SubTreeXfmrYangToDb = func(inParams XfmrParams) (map[string]map[string]db.Value, error) {
	tv := tvRoot(inParams.ygRoot, false)
	if tv == nil {
		return nil, nil
	}
	targetUriPath, _, _ := XfmrRemoveXPATHPredicates(inParams.requestUri)
	targetUriPath = tvNormalizePath(targetUriPath)
	if tvIsReadOnly(targetUriPath) {
		return nil, tlerr.NotSupported("topovalid state is read-only: " + targetUriPath)
	}
	ifName := NewPathInfo(inParams.uri).Var("name")
	res := map[string]map[string]db.Value{}

	if inParams.oper == DELETE {
		return tvDeleteMap(inParams, targetUriPath, ifName)
	}

	if m, err := tvSettingsFields(tv.Settings); err != nil {
		return nil, err
	} else if len(m) > 0 {
		res[TV_CONFIG_TABLE] = map[string]db.Value{TV_CONFIG_KEY: {Field: m}}
	}

	if tv.Interfaces != nil {
		rows := map[string]db.Value{}
		for name, ifc := range tv.Interfaces.Interface {
			if ifName != "" && name != ifName {
				continue
			}
			if ifc == nil || ifc.Config == nil {
				continue
			}
			if f := tvIntentFields(ifc.Config); len(f) > 0 {
				rows[name] = db.Value{Field: f}
			}
		}
		if len(rows) > 0 {
			res[TV_INTENT_TABLE] = rows
		}
	}
	return res, nil
}

// tvSettingsFields maps settings/config to the fields of TOPOVALID_CONFIG|global (pure).
//
// Leaving operator-override withdraws the acknowledgement, as `config topovalid mode` does,
// so entering the mode again asks again. An explicit false together with operator-override
// in the same request is a contradiction and is refused here, before CVL sees it.
func tvSettingsFields(st *ocbinds.OpenconfigTopovalid_Topovalid_Settings) (map[string]string, error) {
	if st == nil || st.Config == nil {
		return nil, nil
	}
	cfg := st.Config
	f := map[string]string{}
	mode := tvYangEnumName(cfg.OperatingMode)
	if mode != "" {
		f[TV_FIELD_MODE] = mode
	}
	if cfg.OperatorOverrideAcknowledged != nil {
		f[TV_FIELD_ACK] = strconv.FormatBool(*cfg.OperatorOverrideAcknowledged)
	}
	if mode == "operator-override" && f[TV_FIELD_ACK] == "false" {
		return nil, tlerr.InvalidArgs("operating-mode operator-override needs operator-override-acknowledged true")
	}
	if mode != "" && mode != "operator-override" {
		if _, given := f[TV_FIELD_ACK]; !given {
			f[TV_FIELD_ACK] = "false"
		}
	}
	return f, nil
}

// tvIntentFields maps interface/config to the chassis ID fields of TOPOLOGY_INTENT (pure).
func tvIntentFields(c *ocbinds.OpenconfigTopovalid_Topovalid_Interfaces_Interface_Config) map[string]string {
	f := map[string]string{}
	if c.ExpectedChassisId != nil {
		f[TV_FIELD_CHASSIS] = *c.ExpectedChassisId
	}
	if sub := tvYangEnumName(c.ExpectedChassisIdSubtype); sub != "" {
		f[TV_FIELD_SUBTYPE] = sub
	}
	return f
}

// tvFieldsDelete returns what to hand to translib to remove the named fields from one
// row of CONFIG_DB (pure), and whether there is anything to do.
//
// An empty db.Value deletes the whole row, so it is returned only when no other field
// would be left. A row that holds other intent keeps it and loses only the named fields.
// A row that does not exist, or has none of the fields, gives false: DELETE is idempotent
// and never turns into a delete of the row by accident.
func tvFieldsDelete(row db.Value, fields ...string) (db.Value, bool) {
	drop := map[string]bool{}
	for _, f := range fields {
		drop[f] = true
	}
	keep := 0
	out := db.Value{Field: map[string]string{}}
	for f := range row.Field {
		if f == "NULL" {
			continue
		}
		if drop[f] {
			out.Field[f] = ""
		} else {
			keep++
		}
	}
	if len(out.Field) == 0 {
		return db.Value{}, false
	}
	if keep == 0 {
		return db.Value{}, true
	}
	return out, true
}

// tvIntentDelete is tvFieldsDelete for the chassis ID expectation of TOPOLOGY_INTENT.
func tvIntentDelete(row db.Value, fields ...string) (db.Value, bool) {
	return tvFieldsDelete(row, fields...)
}

func tvDeleteMap(inParams XfmrParams, target, ifName string) (map[string]map[string]db.Value, error) {
	res := map[string]map[string]db.Value{}
	cfgDb := inParams.dbs[db.ConfigDB]
	delSettings := func(fields ...string) error {
		row, err := tvGetEntry(cfgDb, TV_CONFIG_TABLE, TV_CONFIG_KEY)
		if err != nil {
			return err
		}
		if v, ok := tvFieldsDelete(row, fields...); ok {
			res[TV_CONFIG_TABLE] = map[string]db.Value{TV_CONFIG_KEY: v}
		}
		return nil
	}
	delIntent := func(name string, fields ...string) error {
		row, err := tvGetEntry(cfgDb, TV_INTENT_TABLE, name)
		if err != nil {
			return err
		}
		if v, ok := tvIntentDelete(row, fields...); ok {
			if res[TV_INTENT_TABLE] == nil {
				res[TV_INTENT_TABLE] = map[string]db.Value{}
			}
			res[TV_INTENT_TABLE][name] = v
		}
		return nil
	}
	delAllIntent := func() error {
		names, err := tvTableKeys(cfgDb, TV_INTENT_TABLE)
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := delIntent(name, TV_FIELD_CHASSIS, TV_FIELD_SUBTYPE); err != nil {
				return err
			}
		}
		return nil
	}

	var err error
	switch {
	case target == TV_ROOT+"/settings/config/operating-mode":
		err = delSettings(TV_FIELD_MODE, TV_FIELD_ACK) // leaving a mode withdraws the acknowledgement
	case target == TV_ROOT+"/settings/config/operator-override-acknowledged":
		err = delSettings(TV_FIELD_ACK)
	case target == TV_ROOT+"/settings/config" || target == TV_ROOT+"/settings":
		err = delSettings(TV_FIELD_MODE, TV_FIELD_ACK)
	case target == TV_ROOT+"/interfaces" || (target == TV_INTERFACE && ifName == ""):
		err = delAllIntent()
	case target == TV_ROOT:
		if err = delSettings(TV_FIELD_MODE, TV_FIELD_ACK); err == nil {
			err = delAllIntent()
		}
	case target == TV_INTERFACE || target == TV_INTERFACE+"/config":
		if ifName == "" {
			return nil, tlerr.InvalidArgs("interface name is required")
		}
		err = delIntent(ifName, TV_FIELD_CHASSIS, TV_FIELD_SUBTYPE)
	case target == TV_INTERFACE+"/config/expected-chassis-id":
		if ifName == "" {
			return nil, tlerr.InvalidArgs("interface name is required")
		}
		err = delIntent(ifName, TV_FIELD_CHASSIS, TV_FIELD_SUBTYPE) // a subtype cannot stand alone
	case target == TV_INTERFACE+"/config/expected-chassis-id-subtype":
		if ifName == "" {
			return nil, tlerr.InvalidArgs("interface name is required")
		}
		err = delIntent(ifName, TV_FIELD_SUBTYPE)
	default:
		return nil, tlerr.NotSupported("DELETE not supported on " + target)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// --- subscribe ---------------------------------------------------------------

// Subscribe_topovalid_xfmr maps the request to the Redis table that backs it.
//
//   - settings, interface/config: CONFIG_DB, ON_CHANGE
//   - interface/state, checks, and every other interface path: STATE_DB
//     TOPOLOGY_VALIDATION_TABLE, ON_CHANGE
//   - summary and its STATE_DB leaves: STATE_DB TOPOVALID_NODE, ON_CHANGE
//   - advised-actions-count, assured-actions-count, discontinuity-time: COUNTERS_DB
//     TOPOVALID_COUNTERS|node, SAMPLE every 30 s (COUNTERS_DB has no on-change notification)
//
// A request that spans several tables (the root, interfaces, one whole interface) is
// mapped to TOPOLOGY_VALIDATION_TABLE only, because the parent-table existence check
// requires every returned table to exist. A collector that wants the counters subscribes to
// the counter leaves.
var Subscribe_topovalid_xfmr SubTreeXfmrSubscribe = func(inParams XfmrSubscInParams) (XfmrSubscOutParams, error) {
	var result XfmrSubscOutParams
	result.dbDataMap = make(RedisDbSubscribeMap)

	if inParams.subscProc == TRANSLATE_EXISTS {
		result.isVirtualTbl = true
		return result, nil
	}
	tvFillSubscribe(&result, tvParseScope(inParams.uri))
	return result, nil
}

func tvFillSubscribe(result *XfmrSubscOutParams, sc tvScope) {
	ifName := sc.ifName
	if ifName == "" {
		ifName = "*"
	}
	result.onChange = OnchangeEnable
	result.nOpts = &notificationOpts{pType: OnChange}
	result.isVirtualTbl = false

	switch sc.section {
	case tvSecSettings:
		result.dbDataMap[db.ConfigDB] = map[string]map[string]map[string]string{
			TV_CONFIG_TABLE: {TV_CONFIG_KEY: {}},
		}
	case tvSecIfConfig:
		result.dbDataMap[db.ConfigDB] = map[string]map[string]map[string]string{
			TV_INTENT_TABLE: {ifName: {}},
		}
	case tvSecSummary, tvSecNode:
		result.dbDataMap[db.StateDB] = map[string]map[string]map[string]string{
			TV_NODE_TABLE: {TV_NODE_KEY: {}},
		}
	case tvSecCounters:
		result.dbDataMap[db.CountersDB] = map[string]map[string]map[string]string{
			TV_COUNTERS_TABLE: {TV_COUNTERS_KEY: {}},
		}
		result.nOpts = &notificationOpts{mInterval: tvCountersSampleInterval, pType: Sample}
		result.needCache = true
	default:
		result.dbDataMap[db.StateDB] = map[string]map[string]map[string]string{
			TV_VALIDATION_TABLE: {ifName: {}},
		}
	}
}

// DbToYangPath_topovalid_path_xfmr resolves list keys for subscribe wildcards. The
// check list has one entry per field of the interface row, not one per row, so check/name
// cannot be resolved from a table key.
var DbToYangPath_topovalid_path_xfmr PathXfmrDbToYangFunc = func(params XfmrDbToYgPathParams) error {
	switch params.tblName {
	case TV_NODE_TABLE, TV_COUNTERS_TABLE, TV_CONFIG_TABLE:
		return nil
	case TV_VALIDATION_TABLE, TV_INTENT_TABLE:
		if len(params.tblKeyComp) == 0 || params.tblKeyComp[0] == "" {
			return fmt.Errorf("missing DB key for table %s", params.tblName)
		}
		params.ygPathKeys[TV_INTERFACE+"/name"] = params.tblKeyComp[0]
	default:
		return fmt.Errorf("unsupported table %s for topovalid path xfmr", params.tblName)
	}
	return nil
}

// --- DB access ---------------------------------------------------------------

func tvGetEntry(d *db.DB, table string, comps ...string) (db.Value, error) {
	if d == nil {
		return db.Value{}, nil
	}
	entry, err := d.GetEntry(&db.TableSpec{Name: table}, db.Key{Comp: comps})
	if err != nil {
		if tlerr.IsTranslibRedisClientEntryNotExist(err) {
			return db.Value{}, nil
		}
		return db.Value{}, err
	}
	return entry, nil
}

// tvTableKeys returns the first key component of every row of a table.
func tvTableKeys(d *db.DB, table string) ([]string, error) {
	if d == nil {
		return nil, nil
	}
	tbl, err := d.GetTable(&db.TableSpec{Name: table})
	if err != nil {
		return nil, err
	}
	keys, err := tbl.GetKeys()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(keys))
	for _, key := range keys {
		if len(key.Comp) > 0 {
			names = append(names, key.Get(0))
		}
	}
	return names, nil
}

// tvPortNames lists the interfaces that have an expectation or a verdict, optionally
// limited to one: the union of the CONFIG_DB rows that carry a chassis ID and the STATE_DB
// verdict rows.
func tvPortNames(cfgDb, stateDb *db.DB, only string) ([]string, error) {
	seen := map[string]struct{}{}
	add := func(n string) {
		if n != "" && (only == "" || n == only) {
			seen[n] = struct{}{}
		}
	}
	names, err := tvTableKeys(stateDb, TV_VALIDATION_TABLE)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		add(n)
	}
	cfgNames, err := tvTableKeys(cfgDb, TV_INTENT_TABLE)
	if err != nil {
		return nil, err
	}
	for _, n := range cfgNames {
		if only != "" && n != only {
			continue
		}
		row, err := tvGetEntry(cfgDb, TV_INTENT_TABLE, n)
		if err != nil {
			return nil, err
		}
		if _, ok := row.Field[TV_FIELD_CHASSIS]; ok {
			add(n)
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// --- populate ----------------------------------------------------------------

func tvPopulate(tv *ocbinds.OpenconfigTopovalid_Topovalid, cfgDb, stateDb, countersDb *db.DB, sc tvScope) error {
	if tv == nil {
		return fmt.Errorf("topovalid container is not available")
	}

	if sc.wantSettings() {
		row, err := tvGetEntry(cfgDb, TV_CONFIG_TABLE, TV_CONFIG_KEY)
		if err != nil {
			return err
		}
		if tv.Settings == nil {
			tv.Settings = &ocbinds.OpenconfigTopovalid_Topovalid_Settings{}
		}
		ygot.BuildEmptyTree(tv.Settings)
		tvFillSettingsConfig(tv.Settings.Config, row)
		tvFillSettingsState(tv.Settings.State, row)
	}

	if sc.wantNode() || sc.wantCounters() {
		if tv.Summary == nil {
			tv.Summary = &ocbinds.OpenconfigTopovalid_Topovalid_Summary{}
		}
		ygot.BuildEmptyTree(tv.Summary)
		if sc.wantNode() {
			node, err := tvGetEntry(stateDb, TV_NODE_TABLE, TV_NODE_KEY)
			if err != nil {
				return err
			}
			tvFillSummaryNode(tv.Summary.State, node)
		}
		if sc.wantCounters() {
			counters, err := tvGetEntry(countersDb, TV_COUNTERS_TABLE, TV_COUNTERS_KEY)
			if err != nil {
				return err
			}
			tvFillSummaryCounters(tv.Summary.State, counters)
		}
	}

	if !sc.wantInterfaces() {
		return nil
	}
	if tv.Interfaces == nil {
		tv.Interfaces = &ocbinds.OpenconfigTopovalid_Topovalid_Interfaces{}
	}
	ports, err := tvPortNames(cfgDb, stateDb, sc.ifName)
	if err != nil {
		return err
	}
	for _, port := range ports {
		ifc, err := tvGetOrCreateInterface(tv.Interfaces, port)
		if err != nil {
			return err
		}
		if err := tvPopulateInterface(ifc, port, cfgDb, stateDb, sc); err != nil {
			return err
		}
	}
	return nil
}

func tvGetOrCreateInterface(ifaces *ocbinds.OpenconfigTopovalid_Topovalid_Interfaces, name string) (*ocbinds.OpenconfigTopovalid_Topovalid_Interfaces_Interface, error) {
	ifc, ok := ifaces.Interface[name]
	if !ok {
		var err error
		ifc, err = ifaces.NewInterface(name)
		if err != nil {
			return nil, err
		}
	}
	ygot.BuildEmptyTree(ifc)
	return ifc, nil
}

func tvPopulateInterface(ifc *ocbinds.OpenconfigTopovalid_Topovalid_Interfaces_Interface, port string, cfgDb, stateDb *db.DB, sc tvScope) error {
	if sc.wantIfConfig() {
		row, err := tvGetEntry(cfgDb, TV_INTENT_TABLE, port)
		if err != nil {
			return err
		}
		tvFillInterfaceConfig(ifc.Config, port, row)
	}
	var verdictRow db.Value
	if sc.wantIfState() || sc.wantIfChecks() {
		var err error
		if verdictRow, err = tvGetEntry(stateDb, TV_VALIDATION_TABLE, port); err != nil {
			return err
		}
	}
	if sc.wantIfState() {
		intent, err := tvGetEntry(stateDb, TV_INTENT_STATE_TABLE, port)
		if err != nil {
			return err
		}
		tvFillInterfaceState(ifc.State, port, verdictRow, intent)
	}
	if sc.wantIfChecks() {
		if err := tvFillChecks(ifc.Checks, verdictRow, sc.checkName); err != nil {
			return err
		}
	}
	return nil
}

// --- leaf fillers (pure, unit-tested) -----------------------------------------

// tvEffectiveMode is the mode the daemons run in. The daemons fall back to advisory when
// operator-override is configured without the acknowledgement (daemons.read_global), so
// the state says what is happening and not what was asked for. A value that is not a mode
// is reported as monitor, which is what the daemons do.
func tvEffectiveMode(row db.Value) (string, bool) {
	ack := row.Get(TV_FIELD_ACK) == "true"
	mode := row.Get(TV_FIELD_MODE)
	switch mode {
	case "advisory", "monitor":
	case "operator-override":
		if !ack {
			mode = "advisory"
		}
	default:
		mode = "monitor"
	}
	return mode, ack
}

func tvFillSettingsConfig(c *ocbinds.OpenconfigTopovalid_Topovalid_Settings_Config, row db.Value) {
	tvSetEnum(&c.OperatingMode, row.Get(TV_FIELD_MODE))
	c.OperatorOverrideAcknowledged = tvParseBool(row.Get(TV_FIELD_ACK))
}

func tvFillSettingsState(st *ocbinds.OpenconfigTopovalid_Topovalid_Settings_State, row db.Value) {
	mode, ack := tvEffectiveMode(row)
	tvSetEnum(&st.OperatingMode, mode)
	st.OperatorOverrideAcknowledged = &ack
}

func tvFillInterfaceConfig(c *ocbinds.OpenconfigTopovalid_Topovalid_Interfaces_Interface_Config, port string, row db.Value) {
	name := port
	c.Name = &name
	c.ExpectedChassisId = tvStringPtr(row.Get(TV_FIELD_CHASSIS))
	tvSetEnum(&c.ExpectedChassisIdSubtype, tvChassisSubtype(row.Get(TV_FIELD_SUBTYPE)))
}

// tvEffectiveChassis returns the chassis ID expectation that the daemons evaluate. intentd
// stores the effective entry (profile and DEVICE_NEIGHBOR fallback applied) as JSON in the
// field `canonical`.
func tvEffectiveChassis(intent db.Value) (string, string) {
	raw := intent.Get("canonical")
	if raw == "" {
		return "", ""
	}
	var eff map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &eff); err != nil {
		return "", ""
	}
	id, _ := eff[TV_FIELD_CHASSIS].(string)
	var sub string
	switch v := eff[TV_FIELD_SUBTYPE].(type) {
	case string:
		sub = v
	case float64:
		sub = strconv.Itoa(int(v))
	}
	return id, tvChassisSubtype(sub)
}

func tvFillInterfaceState(st *ocbinds.OpenconfigTopovalid_Topovalid_Interfaces_Interface_State, port string, row, intent db.Value) {
	name := port
	st.Name = &name
	id, sub := tvEffectiveChassis(intent)
	st.ExpectedChassisId = tvStringPtr(id)
	tvSetEnum(&st.ExpectedChassisIdSubtype, sub)
	tvSetEnum(&st.Verdict, tvYangName(row.Get("status")))
	for _, c := range tvSplitList(row.Get("failed_checks")) {
		var chk ocbinds.E_OpenconfigTopovalid_CheckName
		if tvSetEnum(&chk, tvYangName(c)) {
			st.FailedCheck = append(st.FailedCheck, chk)
		}
	}
	tvSetEnum(&st.MitigationState, tvMitigationName(row.Get("mitigation_state")))
	st.LastChange = tvTime(row.Get("last_change"))
}

// tvFillChecks fills the checks the model has. The model has one: chassis-id, which the
// adjacency engine stores as the field adjacency.chassis_id with its .exp and .obs.
func tvFillChecks(checks *ocbinds.OpenconfigTopovalid_Topovalid_Interfaces_Interface_Checks, row db.Value, only string) error {
	if _, ok := row.Field[TV_DBFIELD_CHASSIS]; !ok {
		return nil
	}
	if only != "" && only != TV_CHECK_CHASSIS {
		return nil
	}
	var key ocbinds.E_OpenconfigTopovalid_CheckName
	if !tvSetEnum(&key, TV_CHECK_CHASSIS) {
		return fmt.Errorf("check-name %q is not in the generated model", TV_CHECK_CHASSIS)
	}
	chk, ok := checks.Check[key]
	if !ok {
		var err error
		if chk, err = checks.NewCheck(key); err != nil {
			return err
		}
	}
	ygot.BuildEmptyTree(chk)
	chk.State.Name = key
	tvSetEnum(&chk.State.Result, strings.ToLower(row.Get(TV_DBFIELD_CHASSIS)))
	chk.State.ExpectedValue = tvStringPtr(row.Get(TV_DBFIELD_CHASSIS + ".exp"))
	chk.State.ObservedValue = tvStringPtr(row.Get(TV_DBFIELD_CHASSIS + ".obs"))
	return nil
}

func tvFillSummaryNode(st *ocbinds.OpenconfigTopovalid_Topovalid_Summary_State, e db.Value) {
	st.TopologyScore = tvParseFloat(e.Get("topology_score"))
	tvSetEnum(&st.AdmissionRecommendation, e.Get("admission"))
	st.MismatchPortCount = tvParseUint32(e.Get("n_mismatch"))
}

func tvFillSummaryCounters(st *ocbinds.OpenconfigTopovalid_Topovalid_Summary_State, e db.Value) {
	st.AdvisedActionsCount = tvParseUint64(e.Get("advised_actions"))
	st.AssuredActionsCount = tvParseUint64(e.Get("assured_actions"))
	st.DiscontinuityTime = tvTime(e.Get("since"))
}

// --- value helpers -----------------------------------------------------------

func tvParseUint64(s string) *uint64 {
	if s == "" {
		return nil
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return nil
	}
	return &v
}

// tvYangName turns a database enum word into a YANG enum name: MISMATCH -> mismatch,
// NO_NEIGHBOR -> no-neighbor, chassis_id -> chassis-id.
func tvYangName(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "_", "-"))
}

// tvMitigationName maps the daemon's eight mitigation states to the five of the model.
//
//	IDLE, PENDING, OBSERVED      idle, pending, observed
//	ADVISED, ESCALATED           alarmed   (a leased alarm; the port is not held)
//	HOLDING, HELD, PROBING       held      (a bounded hold is in progress)
func tvMitigationName(s string) string {
	switch s {
	case "IDLE":
		return "idle"
	case "PENDING":
		return "pending"
	case "OBSERVED":
		return "observed"
	case "ADVISED", "ESCALATED":
		return "alarmed"
	case "HOLDING", "HELD", "PROBING":
		return "held"
	}
	return ""
}

var tvChassisSubtypeByNumber = map[string]string{
	"1": "chassis-component", "2": "interface-alias", "3": "port-component",
	"4": "mac-address", "5": "network-address", "6": "interface-name", "7": "local",
}

// tvChassisSubtype accepts what CONFIG_DB allows, a number 1..7 or a name (IEEE Std
// 802.1AB-2026 Table 8-2), and returns the YANG enum name or "".
func tvChassisSubtype(s string) string {
	if s == "" {
		return ""
	}
	if name, ok := tvChassisSubtypeByNumber[s]; ok {
		return name
	}
	for _, name := range tvChassisSubtypeByNumber {
		if name == s {
			return s
		}
	}
	return ""
}

// tvTime renders epoch seconds as a yang:date-and-time, or nil when absent or malformed.
func tvTime(s string) *string {
	if s == "" {
		return nil
	}
	sec, err := strconv.ParseFloat(s, 64)
	if err != nil || sec <= 0 {
		return nil
	}
	t := time.Unix(int64(sec), 0).UTC().Format(time.RFC3339)
	return &t
}

func tvStringPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func tvSplitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func tvParseUint32(s string) *uint32 {
	if s == "" {
		return nil
	}
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return nil
	}
	u := uint32(v)
	return &u
}

func tvParseFloat(s string) *float64 {
	if s == "" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}

// tvParseBool returns nil for an absent or malformed value so that the leaf is omitted
// instead of reported as false.
func tvParseBool(s string) *bool {
	if s == "" {
		return nil
	}
	v, err := strconv.ParseBool(s)
	if err != nil {
		return nil
	}
	return &v
}

// tvGoEnum is the part of a ygot-generated enumeration type that is needed to translate
// between a YANG enum name and its numeric value.
type tvGoEnum interface {
	ΛMap() map[string]map[int64]ygot.EnumDefinition
}

// tvYangEnumName returns the YANG enum name of a ygot enumeration value, or "" when it is
// unset. It is the inverse of tvSetEnum and, like it, does not depend on generated
// constant names.
func tvYangEnumName(v interface{}) string {
	rv := reflect.ValueOf(v)
	if !rv.IsValid() || rv.Kind() != reflect.Int64 || rv.Int() == 0 {
		return ""
	}
	enum, ok := v.(tvGoEnum)
	if !ok {
		return ""
	}
	return enum.ΛMap()[rv.Type().Name()][rv.Int()].Name
}

// tvSetEnum sets a ygot enumeration field from the YANG enum name stored in the database.
// The enum is resolved through the generated definition table of the field's own type. An
// unknown or empty name leaves the field unset.
func tvSetEnum(field interface{}, name string) bool {
	if name == "" {
		return false
	}
	rv := reflect.ValueOf(field)
	if rv.Kind() != reflect.Ptr || rv.IsNil() {
		return false
	}
	ev := rv.Elem()
	enum, ok := ev.Interface().(tvGoEnum)
	if !ok || ev.Kind() != reflect.Int64 {
		return false
	}
	for id, def := range enum.ΛMap()[ev.Type().Name()] {
		if def.Name == name {
			ev.SetInt(id)
			return true
		}
	}
	log.Warningf("topovalid: value %q is not valid for %s", name, ev.Type().Name())
	return false
}
