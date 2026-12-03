#!/usr/bin/env python3
"""Tests for scripts/enum-values.py.

Run: python3 scripts/enum_values_test.py
"""

import importlib.util
import pathlib
import tempfile
import unittest

_MOD_PATH = pathlib.Path(__file__).with_name("enum-values.py")
_spec = importlib.util.spec_from_file_location("enum_values", _MOD_PATH)
assert _spec and _spec.loader
ev = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(ev)


def spec_with(props: dict, extra: dict | None = None) -> dict:
    schemas = {"P": {"type": "object", "properties": props}}
    schemas.update(extra or {})
    return {"components": {"schemas": schemas}}


class TestEnumValues(unittest.TestCase):
    def test_array_of_enum_keeps_spec_order(self):
        s = spec_with({"enabled": {"type": "array", "items": {"type": "string", "enum": ["read", "exec", "write"]}}})
        self.assertEqual(ev.enum_values(s, "P.enabled"), ["read", "exec", "write"])

    def test_nullable_enum(self):
        s = spec_with({"owner": {"anyOf": [{"type": "string", "enum": ["disabled", "native"]}, {"type": "null"}]}})
        self.assertEqual(ev.enum_values(s, "P.owner"), ["disabled", "native"])

    def test_ref_is_followed(self):
        s = spec_with({"op": {"$ref": "#/components/schemas/Op"}}, {"Op": {"type": "string", "enum": ["a", "b"]}})
        self.assertEqual(ev.enum_values(s, "P.op"), ["a", "b"])

    def test_not_an_enum_fails(self):
        s = spec_with({"root": {"anyOf": [{"type": "string"}, {"type": "null"}]}})
        with self.assertRaises(ev.EnumError):
            ev.enum_values(s, "P.root")

    def test_missing_property_fails(self):
        with self.assertRaises(ev.EnumError):
            ev.enum_values(spec_with({}), "P.gone")

    def test_missing_schema_fails(self):
        with self.assertRaises(ev.EnumError):
            ev.enum_values(spec_with({}), "Q.x")

    def test_ambiguous_union_fails(self):
        s = spec_with({"x": {"anyOf": [{"type": "string", "enum": ["a"]}, {"type": "string", "enum": ["b"]}]}})
        with self.assertRaises(ev.EnumError):
            ev.enum_values(s, "P.x")

    def test_go_name(self):
        self.assertEqual(ev.go_name("HostPolicy.service_owner"), "HostPolicyServiceOwnerValues")
        self.assertEqual(ev.go_name("HostPolicy.enabled"), "HostPolicyEnabledValues")

    def test_render_and_check(self):
        s = spec_with({"enabled": {"type": "array", "items": {"type": "string", "enum": ["read", "exec"]}}})
        text = ev.render(s, ["P.enabled"])
        self.assertIn("DO NOT EDIT", text.splitlines()[0])
        self.assertIn('var PEnabledValues = []string{\n\t"read",\n\t"exec",\n}\n', text)
        with tempfile.TemporaryDirectory() as d:
            spec_path = pathlib.Path(d, "spec.json")
            out_path = pathlib.Path(d, "enums.gen.go")
            import json

            spec_path.write_text(json.dumps(s))
            self.assertEqual(ev.main(["--check", str(spec_path), str(out_path), "P.enabled"]), 1)
            self.assertEqual(ev.main([str(spec_path), str(out_path), "P.enabled"]), 0)
            self.assertEqual(ev.main(["--check", str(spec_path), str(out_path), "P.enabled"]), 0)
            out_path.write_text(text.replace('"exec"', '"jack"'))
            self.assertEqual(ev.main(["--check", str(spec_path), str(out_path), "P.enabled"]), 1)


if __name__ == "__main__":
    unittest.main()
