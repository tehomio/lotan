#!/usr/bin/env python3
"""Eval stand-in for .lotan/scripts/report_position.py.

The mock python3 shim under evals/fixtures/*/bin intercepts every call to this
script and prints the canned result, so this body never runs. It exists so the
eval workspace has the same script paths the skill names.
"""
