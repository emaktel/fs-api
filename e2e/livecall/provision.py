"""Creates and removes the harness's throwaway accounts on fusionpbx-dev and loads them into f1-dev's FreeSWITCH.

    python provision.py up      # accounts, phones, routing, gateway, ACL node; prints nothing secret
    python provision.py down    # removes every row it made (by domain and by tag) and unloads FreeSWITCH state
    python provision.py check   # lists every destination each routing object can reach, for a human to inspect

Dev only: refuses any database but fusionpbx-dev and any FreeSWITCH host but f1-dev.
"""
import json
import secrets
import sys
from pathlib import Path

import topology as T
from remote import fs_cli, sql, ssh

STATE = Path(__file__).with_name(".state.json")


def q(s: str | None) -> str:
    return "NULL" if s is None else "'" + str(s).replace("'", "''") + "'"


def ctx(d):
    return d["name"]


def dialplan(d, name, number, order, xml, app_uuid=None, context=None, continue_="false"):
    du = T.uid(f"dialplan:{d['name']}:{name}:{number}")
    full = xml.replace("{UUID}", du)
    return (f"INSERT INTO v_dialplans (domain_uuid, dialplan_uuid, app_uuid, hostname, dialplan_context, dialplan_name, dialplan_number,"
            f" dialplan_continue, dialplan_xml, dialplan_order, dialplan_enabled, dialplan_description, insert_date)"
            f" VALUES ({q(d['uuid'])}, {q(du)}, {q(app_uuid)}, NULL, {q(context or ctx(d))}, {q(name)}, {q(number)}, {q(continue_)},"
            f" {q(full)}, {order}, 'true', {q(T.TAG)}, now());\n"), du


def build_up(pw: dict) -> str:
    A, B = T.A, T.B
    out = ["BEGIN;\n", "SET LOCAL app.call_flow_compiler = 'off';\n"]
    for d in T.DOMAINS:
        out.append(f"INSERT INTO v_domains (domain_uuid, domain_name, domain_enabled, domain_description, insert_date, domain_timezone)"
                   f" VALUES ({q(d['uuid'])}, {q(d['name'])}, true, {q(d['desc'])}, now(), 'America/Toronto');\n")
        # New tenants start on call flows; the harness exercises the legacy objects most accounts still route through.
        out.append(f"UPDATE tenant_settings SET routing_mode = 'mixed' WHERE domain_uuid = {q(d['uuid'])};\n")
        # The domain's baseline dialplans, as a new domain gets them (cloned from an untouched new domain).
        out.append(f"""INSERT INTO v_dialplans (domain_uuid, dialplan_uuid, app_uuid, hostname, dialplan_context, dialplan_name, dialplan_number,
             dialplan_continue, dialplan_xml, dialplan_order, dialplan_enabled, dialplan_description, insert_date)
           SELECT {q(d['uuid'])}, uuid_generate_v5({q(T.NS)}::uuid, 'baseline:' || {q(d['name'])} || ':' || p.dialplan_uuid), p.app_uuid, NULL,
                  {q(d['name'])}, p.dialplan_name, p.dialplan_number, p.dialplan_continue,
                  replace(replace(p.dialplan_xml, p.dialplan_uuid::text, uuid_generate_v5({q(T.NS)}::uuid, 'baseline:' || {q(d['name'])} || ':' || p.dialplan_uuid)::text),
                          'pin_number=87609296', 'pin_number={T.EAVESDROP_PIN}'),
                  p.dialplan_order, p.dialplan_enabled, {q(T.TAG)}, now()
             FROM v_dialplans p
            WHERE p.domain_uuid = '456f6bbe-df49-4802-9136-ca673ba9b0fb' AND p.dialplan_name <> 'Domain_Settings';\n""")
        dp, _ = dialplan(d, "Domain_Settings", None, 18, """<extension name="Domain_Settings" continue="true" uuid="{UUID}">
	<condition field="" expression="">
		<action application="set" data="default_domain_language=en" inline="true"/>
		<action application="set" data="timezone=America/Toronto" inline="true"/>
	</condition>
</extension>""", app_uuid="7c7ca165-0a4b-4806-9f6d-86aef24d94fb", continue_="true")
        out.append(dp)

    # Users and phones.
    for d, ext in T.PHONES:
        uu = T.uid(f"user:{d['name']}:{ext}")
        eu = T.uid(f"ext:{d['name']}:{ext}")
        out.append(f"INSERT INTO v_users (user_uuid, domain_uuid, username, user_email, user_enabled, first_name, last_name, insert_date)"
                   f" VALUES ({q(uu)}, {q(d['uuid'])}, {q('lct-' + d['name'][4] + ext)}, {q('lct-' + d['name'][4] + ext + '@blackhole.postmarkapp.com')},"
                   f" 'true', 'LCT', {q('Phone ' + ext)}, now());\n")
        out.append(f"INSERT INTO v_user_domains (user_uuid, domain_uuid) VALUES ({q(uu)}, {q(d['uuid'])});\n")
        fm = T.FOLLOW_ME.get(ext) if d is A else None
        fmu = T.uid(f"followme:{d['name']}:{ext}") if fm else None
        if fm:
            out.append(f"INSERT INTO v_follow_me (domain_uuid, follow_me_uuid, follow_me_enabled, follow_me_ignore_busy, insert_date)"
                       f" VALUES ({q(d['uuid'])}, {q(fmu)}, 'true', 'false', now());\n")
            for i, dest in enumerate(fm):
                out.append(f"INSERT INTO v_follow_me_destinations (domain_uuid, follow_me_uuid, follow_me_destination_uuid, follow_me_destination,"
                           f" follow_me_delay, follow_me_timeout, follow_me_prompt, follow_me_order, insert_date)"
                           f" VALUES ({q(d['uuid'])}, {q(fmu)}, {q(T.uid('fmd:' + ext + ':' + dest))}, {q(dest)}, 0, 20, NULL, {i}, now());\n")
        out.append(f"""INSERT INTO v_extensions (extension_uuid, domain_uuid, extension, password, accountcode, effective_caller_id_name,
             effective_caller_id_number, outbound_caller_id_name, outbound_caller_id_number, directory_visible, directory_exten_visible,
             limit_max, user_context, call_timeout, call_group, user_record, enabled, description, max_registrations,
             follow_me_uuid, follow_me_enabled, do_not_disturb, forward_all_enabled, forward_busy_enabled, forward_no_answer_enabled,
             forward_user_not_registered_enabled, insert_date)
           VALUES ({q(eu)}, {q(d['uuid'])}, {q(ext)}, {q(pw[d['name'] + ':' + ext])}, {q(d['name'])}, {q('LCT ' + ext)}, {q(ext)},
             'LCT Test', '15550100000', 'true', 'true', '5', {q(d['name'])}, 15, {q(T.CALL_GROUP.get(ext) if d is A else None)},
             {q('all' if (d is A and ext in T.RECORD_ALL) else None)}, 'true', {q(T.TAG)}, '2', {q(fmu)}, {q('true' if fm else 'false')},
             'false', 'false', 'false', 'false', 'false', now());\n""")
        out.append(f"INSERT INTO v_extension_users (extension_user_uuid, domain_uuid, extension_uuid, user_uuid, insert_date)"
                   f" VALUES ({q(T.uid('extuser:' + d['name'] + ':' + ext))}, {q(d['uuid'])}, {q(eu)}, {q(uu)}, now());\n")
    for d, ext in T.VOICEMAIL:
        out.append(f"INSERT INTO v_voicemails (domain_uuid, voicemail_uuid, voicemail_id, voicemail_password, voicemail_mail_to, voicemail_enabled,"
                   f" voicemail_attach_file, voicemail_local_after_email, voicemail_transcription_enabled, voicemail_tutorial, voicemail_description, insert_date)"
                   f" VALUES ({q(d['uuid'])}, {q(T.uid('vm:' + d['name'] + ':' + ext))}, {q(ext)}, {q(str(secrets.randbelow(900000) + 100000))}, NULL, 'true',"
                   f" 'false', 'true', 'false', 'false', {q(T.TAG)}, now());\n")

    # Ring groups (FusionPBX's ring_groups Lua app), each with its dialplan.
    for ext, (strategy, members, timeout, vm, follow) in T.RING_GROUPS.items():
        rg = T.uid(f"rg:{ext}")
        dp, du = dialplan(A, f"LCT ring group {ext}", ext, 101, f"""<extension name="LCT ring group {ext}" continue="" uuid="{{UUID}}">
	<condition field="destination_number" expression="^{ext}$">
		<action application="ring_ready" data=""/>
		<action application="set" data="ring_group_uuid={rg}"/>
		<action application="lua" data="app.lua ring_groups"/>
	</condition>
</extension>""", app_uuid="1d61fb65-1eec-bc73-a6ee-a6203b4fe6f2")
        out.append(dp)
        out.append(f"""INSERT INTO v_ring_groups (domain_uuid, ring_group_uuid, ring_group_name, ring_group_extension, ring_group_context,
             ring_group_strategy, ring_group_timeout_app, ring_group_timeout_data, ring_group_enabled, ring_group_description, dialplan_uuid,
             ring_group_call_timeout, ring_group_follow_me_enabled, ring_group_call_forward_enabled, ring_group_forward_enabled, insert_date)
           VALUES ({q(A['uuid'])}, {q(rg)}, {q('LCT RG ' + ext)}, {q(ext)}, {q(ctx(A))}, {q(strategy)}, 'transfer', {q(vm + ' XML ' + ctx(A))},
             'true', {q(T.TAG)}, {q(du)}, {timeout * len(members) + 5}, {q('true' if follow else 'false')}, 'false', 'false', now());\n""")
        for i, m in enumerate(members):
            out.append(f"INSERT INTO v_ring_group_destinations (ring_group_destination_uuid, domain_uuid, ring_group_uuid, destination_number,"
                       f" destination_delay, destination_timeout, destination_prompt, destination_enabled, insert_date)"
                       f" VALUES ({q(T.uid('rgd:' + ext + ':' + m))}, {q(A['uuid'])}, {q(rg)}, {q(m)}, {0 if strategy == 'simultaneous' else 0}, {timeout}, NULL, true, now());\n")

    # Call center queues (mod_callcenter through FusionPBX's callcenter.conf Lua).
    for ext, (strategy, agents, agent_timeout, max_wait, timeout_to) in T.QUEUES.items():
        qu = T.uid(f"queue:{ext}")
        dp, du = dialplan(A, f"LCT queue {ext}", ext, 230, f"""<extension name="LCT queue {ext}" continue="" uuid="{{UUID}}">
	<condition field="destination_number" expression="^(callcenter\\+)?{ext}$">
		<action application="answer" data=""/>
		<action application="set" data="call_center_queue_uuid={qu}"/>
		<action application="set" data="queue_extension={ext}"/>
		<action application="set" data="cc_export_vars=${{cc_export_vars}},call_center_queue_uuid,sip_h_Alert-Info,hold_music"/>
		<action application="set" data="hangup_after_bridge=true"/>
		<action application="callcenter" data="{ext}@{ctx(A)}"/>
		<action application="transfer" data="{timeout_to} XML {ctx(A)}"/>
	</condition>
</extension>""", app_uuid="95788e50-9500-079e-2807-fd530b0ea370")
        out.append(dp)
        out.append(f"""INSERT INTO v_call_center_queues (call_center_queue_uuid, domain_uuid, dialplan_uuid, queue_name, queue_extension, queue_strategy,
             queue_moh_sound, queue_time_base_score, queue_max_wait_time, queue_max_wait_time_with_no_agent, queue_max_wait_time_with_no_agent_time_reached,
             queue_tier_rules_apply, queue_tier_rule_wait_second, queue_tier_rule_no_agent_no_wait, queue_tier_rule_wait_multiply_level,
             queue_discard_abandoned_after, queue_abandoned_resume_allowed, queue_description, queue_context, insert_date)
           VALUES ({q(qu)}, {q(A['uuid'])}, {q(du)}, {q('LCT-Q' + ext)}, {q(ext)}, {q(strategy)}, 'local_stream://default', 'system', {max_wait}, 0, 5,
             'false', 0, 'true', 'false', 60, 'false', {q(T.TAG)}, {q(ctx(A))}, now());\n""")
        for i, ag in enumerate(agents):
            au = T.uid(f"agent:{ext}:{ag}")
            out.append(f"""INSERT INTO v_call_center_agents (call_center_agent_uuid, domain_uuid, agent_name, agent_type, agent_call_timeout, agent_contact,
                 agent_status, agent_max_no_answer, agent_wrap_up_time, agent_reject_delay_time, agent_busy_delay_time, agent_no_answer_delay_time,
                 user_uuid, insert_date)
               VALUES ({q(au)}, {q(A['uuid'])}, {q('lct-' + ag + '-q' + ext)}, 'callback', {agent_timeout}, {q('user/' + ag + '@' + ctx(A))}, 'Available',
                 0, 0, 0, 0, '0', {q(T.uid('user:' + ctx(A) + ':' + ag))}, now());\n""")
            out.append(f"INSERT INTO v_call_center_tiers (call_center_tier_uuid, domain_uuid, agent_name, queue_name, tier_level, tier_position,"
                       f" call_center_queue_uuid, call_center_agent_uuid, insert_date)"
                       f" VALUES ({q(T.uid('tier:' + ext + ':' + ag))}, {q(A['uuid'])}, {q(au)}, {q(ext + '@' + ctx(A))}, 1, {i + 1}, {q(qu)}, {q(au)}, now());\n")

    # The IVR menu.
    for ext, opts in T.IVR.items():
        iv = T.uid(f"ivr:{ext}")
        dp, du = dialplan(A, f"LCT IVR {ext}", ext, 101, f"""<extension name="LCT IVR {ext}" continue="false" uuid="{{UUID}}">
	<condition field="destination_number" expression="^{ext}$">
		<action application="ring_ready" data=""/>
		<action application="answer" data=""/>
		<action application="sleep" data="500"/>
		<action application="set" data="hangup_after_bridge=true"/>
		<action application="set" data="ringback=local_stream://default"/>
		<action application="set" data="transfer_ringback=local_stream://default"/>
		<action application="set" data="ivr_menu_uuid={iv}"/>
		<action application="ivr" data="{iv}"/>
		<action application="hangup" data=""/>
	</condition>
</extension>""", app_uuid="a5788e9b-58bc-bd1b-df59-fff5d51253ab")
        out.append(dp)
        out.append(f"""INSERT INTO v_ivr_menus (ivr_menu_uuid, domain_uuid, dialplan_uuid, ivr_menu_name, ivr_menu_extension, ivr_menu_greet_long,
             ivr_menu_greet_short, ivr_menu_invalid_sound, ivr_menu_exit_sound, ivr_menu_confirm_attempts, ivr_menu_timeout, ivr_menu_inter_digit_timeout,
             ivr_menu_max_failures, ivr_menu_max_timeouts, ivr_menu_digit_len, ivr_menu_direct_dial, ivr_menu_ringback, ivr_menu_enabled,
             ivr_menu_description, ivr_menu_context, ivr_menu_language, ivr_menu_dialect, ivr_menu_voice, insert_date)
           VALUES ({q(iv)}, {q(A['uuid'])}, {q(du)}, {q('LCT IVR ' + ext)}, {q(ext)}, 'ivr/ivr-that_was_an_invalid_entry.wav', NULL,
             'ivr/ivr-that_was_an_invalid_entry.wav', NULL, 1, 8000, 2000, 2, 2, 1, 'false', 'local_stream://default', 'true',
             {q(T.TAG)}, {q(ctx(A))}, 'en', 'us', 'callie', now());\n""")
        for i, (digit, target) in enumerate(opts.items()):
            out.append(f"INSERT INTO v_ivr_menu_options (ivr_menu_option_uuid, ivr_menu_uuid, domain_uuid, ivr_menu_option_digits, ivr_menu_option_action,"
                       f" ivr_menu_option_param, ivr_menu_option_order, ivr_menu_option_enabled, insert_date)"
                       f" VALUES ({q(T.uid('ivropt:' + ext + ':' + digit))}, {q(iv)}, {q(A['uuid'])}, {q(digit)}, 'menu-exec-app',"
                       f" {q('transfer ' + target + ' XML ' + ctx(A))}, {i}, true, now());\n")

    # Time conditions: 600 always matches (to 102), 601 never does (falls through to 103).
    for ext, (kind, match_to, else_to) in T.TIME_CONDITIONS.items():
        cond = 'wday="1-7"' if kind == "match" else 'year="2001"'
        dp, _ = dialplan(A, f"LCT time condition {ext}", ext, 300, f"""<extension name="LCT time condition {ext}" continue="false" uuid="{{UUID}}">
	<condition field="destination_number" expression="^{ext}$"/>
	<condition {cond} break="on-true">
		<action application="transfer" data="{match_to} XML {ctx(A)}"/>
	</condition>
	<condition field="destination_number" expression="^{ext}$">
		<action application="transfer" data="{else_to} XML {ctx(A)}"/>
	</condition>
</extension>""", app_uuid="4b821450-926b-175a-af93-a03c441818b1")
        out.append(dp)

    # Day/night call flow (FusionPBX call_flow.lua): normal -> 102, alternate -> 103; *700 toggles it.
    cf = T.CALL_FLOW
    cfu = T.uid("callflow:700")
    dp, du = dialplan(A, "LCT day night", cf["ext"], 333, f"""<extension name="LCT day night" continue="" uuid="{{UUID}}">
	<condition field="destination_number" expression="^(?:flow\\+)?\\{cf['code']}$" break="on-true">
		<action application="answer" data=""/>
		<action application="sleep" data="200"/>
		<action application="set" data="feature_code=true"/>
		<action application="set" data="call_flow_uuid={cfu}"/>
		<action application="lua" data="call_flow.lua"/>
	</condition>
	<condition field="destination_number" expression="^{cf['ext']}$">
		<action application="set" data="call_flow_uuid={cfu}"/>
		<action application="lua" data="call_flow.lua"/>
	</condition>
</extension>""", app_uuid="b1b70f85-6b42-429b-8c5a-60c8b02b7d14")
    out.append(dp)
    out.append(f"""INSERT INTO v_call_flows (domain_uuid, call_flow_uuid, dialplan_uuid, call_flow_name, call_flow_extension, call_flow_feature_code,
         call_flow_context, call_flow_status, call_flow_pin_number, call_flow_label, call_flow_app, call_flow_data, call_flow_alternate_label,
         call_flow_alternate_app, call_flow_alternate_data, call_flow_enabled, call_flow_description, insert_date)
       VALUES ({q(A['uuid'])}, {q(cfu)}, {q(du)}, 'LCT day night', {q(cf['ext'])}, {q(cf['code'])}, {q(ctx(A))}, 'true', NULL, 'Day',
         'transfer', {q(cf['normal'] + ' XML ' + ctx(A))}, 'Night', 'transfer', {q(cf['alternate'] + ' XML ' + ctx(A))}, 'true', {q(T.TAG)}, now());\n""")

    # A conference room.
    dp, _ = dialplan(A, "LCT conference", T.CONFERENCE, 340, f"""<extension name="LCT conference" continue="false" uuid="{{UUID}}">
	<condition field="destination_number" expression="^{T.CONFERENCE}$">
		<action application="answer" data=""/>
		<action application="conference" data="lct-{T.CONFERENCE}@default"/>
	</condition>
</extension>""")
    out.append(dp)

    # *612: *611's own steps (the global "Support" dialplan), sending the call into account B instead of EMAK's support.
    dp, _ = dialplan(A, "LCT cross account", T.CROSS_ACCOUNT_CODE, 380, f"""<extension name="LCT cross account" continue="false" uuid="{{UUID}}">
	<condition field="${{user_exists}}" expression="false"/>
	<condition field="destination_number" expression="^\\{T.CROSS_ACCOUNT_CODE}$">
		<action application="set" data="sip_h_X-accountcode=${{accountcode}}"/>
		<action application="set" data="call_direction=local"/>
		<action application="set" data="hangup_after_bridge=true"/>
		<action application="set" data="inherit_codec=true"/>
		<action application="set" data="ignore_display_updates=true"/>
		<action application="export" data="caller_id_name= x${{effective_caller_id_number}} - ${{effective_caller_id_name}} - ${{domain_name}}"/>
		<action application="export" data="effective_caller_id_name= x${{effective_caller_id_number}} - ${{effective_caller_id_name}} - ${{domain_name}}"/>
		<action application="set" data="continue_on_fail=true"/>
		<action application="set" data="domain_name={ctx(B)}"/>
		<action application="set" data="domain_uuid={B['uuid']}" inline="true"/>
		<action application="transfer" data="{T.CROSS_ACCOUNT_TARGET} XML {ctx(B)}"/>
	</condition>
</extension>""")
    out.append(dp)

    # Outbound: 1555010xxxx through the harness's own gateway, before any carrier route (none matches 010 anyway).
    dp, _ = dialplan(A, "LCT outbound to the emulated carrier", None, 90, f"""<extension name="LCT outbound to the emulated carrier" continue="false" uuid="{{UUID}}">
	<condition field="${{user_exists}}" expression="false"/>
	<condition field="destination_number" expression="^({T.OUT_PREFIX}\\d{{4}})$">
		<action application="export" data="call_direction=outbound"/>
		<action application="unset" data="call_timeout"/>
		<action application="set" data="hangup_after_bridge=true"/>
		<action application="set" data="effective_caller_id_name=${{outbound_caller_id_name}}"/>
		<action application="set" data="effective_caller_id_number=${{outbound_caller_id_number}}"/>
		<action application="set" data="callee_id_number=$1"/>
		<action application="bridge" data="sofia/gateway/{T.GATEWAY}/$1"/>
	</condition>
</extension>""", app_uuid="8c914ec3-9fc0-8ab5-4cda-6c9288bdc9a3")
    out.append(dp)
    out.append(f"""INSERT INTO v_gateways (gateway_uuid, domain_uuid, gateway, username, password, proxy, register, expire_seconds, retry_seconds,
         caller_id_in_from, context, profile, hostname, enabled, description, ping, insert_date)
       VALUES ({q(T.GATEWAY)}, {q(A['uuid'])}, 'lct-carrier', 'lct', 'lct', '{T.CARRIER_IP}:{T.CARRIER_PORT}', 'false', 800, 30, 'true', 'public',
         'external', NULL, 'true', {q(T.TAG)}, NULL, now());\n""")

    # Inbound numbers from the emulated carrier.
    for did, target in T.DIDS.items():
        dp, du = dialplan(A, f"LCT DID {did}", did, 100, f"""<extension name="LCT DID {did}" continue="false" uuid="{{UUID}}">
	<condition field="${{sip_req_user}}" expression="^\\+?1?({did[1:]})$">
		<action application="export" data="call_direction=inbound" inline="true"/>
		<action application="set" data="domain_uuid={A['uuid']}" inline="true"/>
		<action application="set" data="domain_name={ctx(A)}" inline="true"/>
		<action application="transfer" data="{target} XML {ctx(A)}"/>
	</condition>
</extension>""", app_uuid="c03b422e-13a8-bd1b-e42b-b6b9b4d27ce4", context="public")
        out.append(dp)
        out.append(f"""INSERT INTO v_destinations (domain_uuid, destination_uuid, dialplan_uuid, destination_type, destination_number, destination_context,
             destination_app, destination_data, destination_enabled, destination_description, destination_type_voice, insert_date)
           VALUES ({q(A['uuid'])}, {q(T.uid('dest:' + did))}, {q(du)}, 'inbound', {q(did)}, 'public', 'transfer', {q(target + ' XML ' + ctx(A))},
             'true', {q(T.TAG)}, 1, now());\n""")

    # Only the emulated carrier's own loopback address may enter the public context without auth.
    out.append(f"""INSERT INTO v_access_control_nodes (access_control_node_uuid, access_control_uuid, node_type, node_cidr, node_description, insert_date)
       SELECT {q(T.uid('acl:providers:carrier'))}, access_control_uuid, 'allow', '{T.CARRIER_IP}/32', {q(T.TAG + ' (temporary)')}, now()
         FROM v_access_controls WHERE access_control_name = 'providers';\n""")
    out.append("COMMIT;\n")
    return "".join(out)


def build_down() -> str:
    ids = ", ".join(q(d["uuid"]) for d in T.DOMAINS)
    return f"""BEGIN;
SET LOCAL app.call_flow_compiler = 'on';
-- What the harness's calls left behind: live rows, records, CDRs, recordings' rows, transcriptions, the contacts and
-- conversation threads made for the outside caller, audit rows.
CREATE TEMP TABLE lct_calls ON COMMIT DROP AS
  SELECT call_uuid AS id FROM call_records WHERE domain_uuid IN ({ids})
  UNION SELECT xml_cdr_uuid FROM v_xml_cdr WHERE domain_uuid IN ({ids});
CREATE TEMP TABLE lct_rooms ON COMMIT DROP AS SELECT room_id AS id FROM chat_rooms WHERE domain_uuid IN ({ids});
CREATE TEMP TABLE lct_contacts ON COMMIT DROP AS SELECT contact_uuid AS id FROM v_contacts WHERE domain_uuid IN ({ids});
DELETE FROM calls_private.live_call_ended WHERE account_id IN ({ids});
DELETE FROM calls_private.live_call_roots WHERE routed_domain IN ({ids}) OR placing_domain IN ({ids});
DELETE FROM calls_private.live_call_shadow WHERE account_id IN ({ids});
DELETE FROM call_record_analyses WHERE call_uuid IN (SELECT id FROM lct_calls);
DELETE FROM call_insights WHERE call_uuid IN (SELECT id FROM lct_calls);
DELETE FROM support_call_tickets WHERE call_uuid IN (SELECT id FROM lct_calls);
DELETE FROM cdr_private.call_record_journey_facts WHERE call_uuid IN (SELECT id FROM lct_calls);
DELETE FROM cdr_private.call_record_origins WHERE call_uuid IN (SELECT id FROM lct_calls) OR source_call_uuid IN (SELECT id FROM lct_calls);
DELETE FROM call_recording_call_links WHERE call_uuid IN (SELECT id FROM lct_calls);
DELETE FROM cdr_reconcile_queue WHERE call_uuid IN (SELECT id FROM lct_calls);
DELETE FROM call_records WHERE domain_uuid IN ({ids});
DELETE FROM v_call_transcriptions WHERE domain_uuid IN ({ids});
DELETE FROM v_xml_cdr_flow WHERE domain_uuid IN ({ids});
DELETE FROM v_xml_cdr_json WHERE domain_uuid IN ({ids});
DELETE FROM v_xml_cdr WHERE domain_uuid IN ({ids});
DELETE FROM v_xml_cdr_recording_logs WHERE recording_uuid IN (SELECT recording_uuid FROM call_recordings WHERE domain_uuid IN ({ids}));
DELETE FROM call_recordings WHERE domain_uuid IN ({ids});
DELETE FROM v_voicemail_messages WHERE domain_uuid IN ({ids});
DELETE FROM chat_messages WHERE room_id IN (SELECT id FROM lct_rooms);
DELETE FROM chat_attachments WHERE room_id IN (SELECT id FROM lct_rooms);
DELETE FROM conversation_read_state WHERE room_id IN (SELECT id FROM lct_rooms);
DELETE FROM room_participants WHERE room_id IN (SELECT id FROM lct_rooms);
DELETE FROM message_threads WHERE room_id IN (SELECT id FROM lct_rooms);
DELETE FROM timeline_reactions WHERE room_id IN (SELECT id FROM lct_rooms);
DELETE FROM notification_preferences WHERE room_id IN (SELECT id FROM lct_rooms);
UPDATE chat_rooms SET thread_id = NULL WHERE domain_uuid IN ({ids});
DELETE FROM contact_threads WHERE domain_uuid IN ({ids});
DELETE FROM chat_rooms WHERE domain_uuid IN ({ids});
DELETE FROM contact_phone_index WHERE contact_uuid IN (SELECT id FROM lct_contacts);
DELETE FROM contact_sharing WHERE contact_uuid IN (SELECT id FROM lct_contacts);
DELETE FROM contact_tag_assignments WHERE contact_uuid IN (SELECT id FROM lct_contacts);
DELETE FROM contact_notes WHERE contact_uuid IN (SELECT id FROM lct_contacts);
DELETE FROM contact_changes WHERE contact_uuid IN (SELECT id FROM lct_contacts);
DELETE FROM v_contact_phones WHERE domain_uuid IN ({ids});
DELETE FROM v_contacts WHERE domain_uuid IN ({ids});
DELETE FROM api_keys WHERE tenant_id IN ({ids});
DELETE FROM phone_number_history WHERE domain_uuid IN ({ids});
DELETE FROM v_access_control_nodes WHERE access_control_node_uuid = {q(T.uid('acl:providers:carrier'))};
DELETE FROM v_gateways WHERE gateway_uuid = {q(T.GATEWAY)};
DELETE FROM v_destinations WHERE domain_uuid IN ({ids});
DELETE FROM v_call_center_tiers WHERE domain_uuid IN ({ids});
DELETE FROM v_call_center_agents WHERE domain_uuid IN ({ids});
DELETE FROM v_call_center_queues WHERE domain_uuid IN ({ids});
DELETE FROM v_ivr_menu_options WHERE domain_uuid IN ({ids});
DELETE FROM v_ivr_menus WHERE domain_uuid IN ({ids});
DELETE FROM v_call_flows WHERE domain_uuid IN ({ids});
DELETE FROM v_ring_group_destinations WHERE domain_uuid IN ({ids});
DELETE FROM v_ring_groups WHERE domain_uuid IN ({ids});
DELETE FROM v_follow_me_destinations WHERE domain_uuid IN ({ids});
DELETE FROM v_extension_users WHERE domain_uuid IN ({ids});
DELETE FROM v_extensions WHERE domain_uuid IN ({ids});
DELETE FROM v_follow_me WHERE domain_uuid IN ({ids});
DELETE FROM v_voicemail_messages WHERE domain_uuid IN ({ids});
DELETE FROM v_voicemails WHERE domain_uuid IN ({ids});
DELETE FROM v_user_domains WHERE domain_uuid IN ({ids});
DELETE FROM v_users WHERE domain_uuid IN ({ids});
DELETE FROM v_dialplans WHERE domain_uuid IN ({ids});
DELETE FROM tenant_settings WHERE domain_uuid IN ({ids});
DELETE FROM v_domains WHERE domain_uuid IN ({ids});
DELETE FROM blackbox WHERE domain_uuid IN ({ids});
COMMIT;
"""


def flush_caches():
    # FusionPBX's file cache: the harness's contexts, its directory entries, the public numbers, the ACL and sofia config.
    names = [f"dialplan.{d['name']}" for d in T.DOMAINS] + ["dialplan.public", "configuration.acl.conf",
             f"configuration.sofia.conf.{T.HOSTNAME}", "configuration.callcenter.conf"]
    names += [f"dialplan.public.{did}" for did in T.DIDS] + [f"dialplan.public:{did}" for did in T.DIDS]
    names += [f"directory.{e}@{d['name']}" for d, e in T.PHONES]
    names += [f"configuration.ivr.conf.{T.uid('ivr:' + x)}" for x in T.IVR]
    ssh(T.FS_HOST, "cd /var/cache/fusionpbx && sudo rm -f " + " ".join(f"'{n}'" for n in names) + " && sudo rm -f dialplan.public*")


def load_freeswitch():
    flush_caches()
    print(fs_cli("reloadacl"))
    print(fs_cli("sofia profile external rescan"))
    for ext, (strategy, agents, agent_timeout, *_rest) in T.QUEUES.items():
        qn = f"{ext}@{T.A['name']}"
        print(fs_cli(f"callcenter_config queue load {qn}"))
        for i, ag in enumerate(agents):
            au = T.uid(f"agent:{ext}:{ag}")
            contact = (f"{{call_timeout={agent_timeout},domain_name={T.A['name']},domain_uuid={T.A['uuid']},"
                       f"extension_uuid={T.uid('ext:' + T.A['name'] + ':' + ag)}}}user/{ag}@{T.A['name']}")
            for c in (f"agent add {au} callback", f"agent set contact {au} {contact}", f"agent set status {au} Available",
                      f"agent set state {au} Waiting", f"agent set max_no_answer {au} 0", f"agent set wrap_up_time {au} 0",
                      f"agent set no_answer_delay_time {au} 0", f"tier add {qn} {au} 1 {i + 1}"):
                print(fs_cli("callcenter_config " + c))


def unload_freeswitch():
    for ext, (_s, agents, *_r) in T.QUEUES.items():
        qn = f"{ext}@{T.A['name']}"
        for ag in agents:
            au = T.uid(f"agent:{ext}:{ag}")
            print(fs_cli(f"callcenter_config tier del {qn} {au}"))
            print(fs_cli(f"callcenter_config agent del {au}"))
        print(fs_cli(f"callcenter_config queue unload {qn}"))
    print(fs_cli(f"sofia profile external killgw {T.GATEWAY}"))
    flush_caches()
    print(fs_cli("reloadacl"))
    for d, e in T.PHONES:
        fs_cli(f"sofia profile internal_{T.FS_INTERNAL_PORT} flush_inbound_reg {e}@{d['name']} reboot")


def main():
    cmd = sys.argv[1] if len(sys.argv) > 1 else ""
    if cmd == "up":
        pw = {f"{d['name']}:{e}": secrets.token_urlsafe(18) for d, e in T.PHONES}
        sql(build_up(pw))
        STATE.write_text(json.dumps({"passwords": pw}))
        load_freeswitch()
        print("provisioned:", ", ".join(d["name"] for d in T.DOMAINS))
    elif cmd == "down":
        unload_freeswitch()
        sql(build_down())
        STATE.unlink(missing_ok=True)
        print("removed:", ", ".join(d["name"] for d in T.DOMAINS))
    elif cmd == "check":
        print(sql(check_sql()))
    else:
        print(__doc__)
        sys.exit(2)


def check_sql() -> str:
    ids = ", ".join(q(d["uuid"]) for d in T.DOMAINS)
    return f"""
SELECT 'extension ' || d.domain_name || ' ' || e.extension, coalesce(e.forward_all_destination,'') || coalesce(e.forward_no_answer_destination,'')
       || ' follow_me=' || e.follow_me_enabled FROM v_extensions e JOIN v_domains d USING (domain_uuid) WHERE e.domain_uuid IN ({ids})
UNION ALL SELECT 'follow-me dest', f.follow_me_destination FROM v_follow_me_destinations f WHERE f.domain_uuid IN ({ids})
UNION ALL SELECT 'ring group ' || r.ring_group_extension, string_agg(g.destination_number, ',') || ' timeout->' || r.ring_group_timeout_data
       FROM v_ring_groups r JOIN v_ring_group_destinations g USING (ring_group_uuid) WHERE r.domain_uuid IN ({ids}) GROUP BY r.ring_group_extension, r.ring_group_timeout_data
UNION ALL SELECT 'queue agent', agent_contact FROM v_call_center_agents WHERE domain_uuid IN ({ids})
UNION ALL SELECT 'ivr option ' || o.ivr_menu_option_digits, o.ivr_menu_option_param FROM v_ivr_menu_options o WHERE o.domain_uuid IN ({ids})
UNION ALL SELECT 'did ' || destination_number, destination_data FROM v_destinations WHERE domain_uuid IN ({ids})
UNION ALL SELECT 'gateway', proxy FROM v_gateways WHERE gateway_uuid = {q(T.GATEWAY)}
UNION ALL SELECT 'dialplan bridge/transfer ' || dialplan_name, string_agg(m[1], ' | ')
       FROM v_dialplans, regexp_matches(dialplan_xml, 'application="(?:bridge|transfer)" data="([^"]+)"', 'g') m
      WHERE domain_uuid IN ({ids}) GROUP BY dialplan_name
ORDER BY 1;"""


if __name__ == "__main__":
    main()
