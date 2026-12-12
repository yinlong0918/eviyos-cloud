#!/usr/bin/python3
"""Test instance (:6035) — same broker credentials, isolated DB."""
import json,os,sys
with open('/root/DO_MLP/.secrets/mqtt.json') as f:
    os.environ.update(json.load(f))
os.execv('/root/DO_MLP/server-test/eviyos-cloud',['eviyos-cloud',*sys.argv[1:]])
