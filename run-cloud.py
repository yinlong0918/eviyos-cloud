#!/usr/bin/python3
"""Load private broker credentials without putting secrets in argv or logs."""
import json,os,sys
with open('/root/DO_MLP/.secrets/mqtt.json') as f:
    os.environ.update(json.load(f))
os.execv('/root/DO_MLP/server/eviyos-cloud',['eviyos-cloud',*sys.argv[1:]])
