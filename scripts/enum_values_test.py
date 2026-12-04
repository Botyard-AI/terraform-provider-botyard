#!/usr/bin/env python3
"""Tests for scripts/enum-values.py.

Run: python3 scripts/enum_values_test.py
"""

import importlib.util
import json
import pathlib
import tempfile
import unittest
from typing import Union

_MOD_PATH = pathlib.Path(__file__).with_name("enum-values.py")
_spec = importlib.util.spec_from_file_location("enum_values", _MOD_PATH)
assert _spec and _spec.loader
ev = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(ev)

# The same aliases as enum-values.py. They are repeated here because the module
# is loaded from a hyphenated filename, which a static checker cannot import.
JSONValue = Union[None, bool, int, float, str, list["JSONValue"], dict[str, "JSONValue"]]
JSONObject = dict[str, JSONValue]


def spec_with(props: JSONObject, extra: JSONObject | None = None) -> JSONObject:
    schemas: JSONObject = {"P": {"type": "object", "properties": props}}
    schemas.update(extra or {})
    return {"components": {"schemas": schemas}}


class TestEnumValues(unittest.TestCase):
    def test_array_of_enum_keeps_spec_order(self) -> None:
        s = spec_with({"enabled": {"type": "array", "items": {"type": "string", "enum": ["read", "exec", "write"]}}})
        self.assertEqual(ev.enum_values(s, "P.enabled"), ["read", "exec", "write"])

    def test_nullable_enum(self) -> None:
        s = spec_with({"owner": {"anyOf": [{"type": "string", "enum": ["disabled", "native"]}, {"type": "null"}]}})
        self.assertEqual(ev.enum_values(s, "P.owner"), ["disabled", "native"])

    def test_ref_is_followed(self) -> None:
        s = spec_with({"op": {"$ref": "#/components/schemas/Op"}}, {"Op": {"type": "string", "enum": ["a", "b"]}})
        self.assertEqual(ev.enum_values(s, "P.op"), ["a", "b"])

    def test_not_an_enum_fails(self) -> None:
        s = spec_with({"root": {"anyOf": [{"type": "string"}, {"type": "null"}]}})
        with self.assertRaises(ev.EnumError):
            ev.enum_values(s, "P.root")

    def test_missing_property_fails(self) -> None:
        with self.assertRaises(ev.EnumError):
            ev.enum_values(spec_with({}), "P.gone")

    def test_missing_schema_fails(self) -> None:
        with self.assertRaises(ev.EnumError):
            ev.enum_values(spec_with({}), "Q.x")

    def test_ambiguous_union_fails(self) -> None:
        s = spec_with({"x": {"anyOf": [{"type": "string", "enum": ["a"]}, {"type": "string", "enum": ["b"]}]}})
        with self.assertRaises(ev.EnumError):
            ev.enum_values(s, "P.x")

    def test_malformed_spec_shapes_fail_closed(self) -> None:
        # Each of these used to escape as AttributeError/KeyError/TypeError.
        cases: dict[str, JSONObject] = {
            "non-string $ref": spec_with({"x": {"$ref": 7}}),
            "dangling $ref": spec_with({"x": {"$ref": "#/components/schemas/Gone"}}),
            "$ref through a list": spec_with({"x": {"$ref": "#/components/schemas/P/required/0"}}),
            "array without items": spec_with({"x": {"type": "array"}}),
            "anyOf not a list": spec_with({"x": {"anyOf": {"type": "string"}}}),
            "schema not an object": spec_with({"x": ["string"]}),
            "non-string member": spec_with({"x": {"type": "string", "enum": ["a", 1]}}),
            "components not an object": {"components": []},
        }
        for name, s in cases.items():
            with self.subTest(name), self.assertRaises(ev.EnumError):
                ev.enum_values(s, "P.x")

    def test_ref_pointer_escapes_are_decoded(self) -> None:
        s = spec_with({"op": {"$ref": "#/components/schemas/a~1b"}}, {"a/b": {"type": "string", "enum": ["z"]}})
        self.assertEqual(ev.enum_values(s, "P.op"), ["z"])

    def test_load_spec_rejects_non_object_and_bad_json(self) -> None:
        with tempfile.TemporaryDirectory() as d:
            for name, body in {"list": "[]", "garbage": "{nope"}.items():
                path = pathlib.Path(d, name + ".json")
                path.write_text(body)
                with self.subTest(name), self.assertRaises(ev.EnumError):
                    ev.load_spec(str(path))
                self.assertEqual(ev.main([str(path), str(pathlib.Path(d, "out.go")), "P.x"]), 2)

    def test_go_name(self) -> None:
        self.assertEqual(ev.go_name("HostPolicy.service_owner"), "HostPolicyServiceOwnerValues")
        self.assertEqual(ev.go_name("HostPolicy.enabled"), "HostPolicyEnabledValues")

    def test_render_and_check(self) -> None:
        s = spec_with({"enabled": {"type": "array", "items": {"type": "string", "enum": ["read", "exec"]}}})
        text = ev.render(s, ["P.enabled"])
        self.assertIn("DO NOT EDIT", text.splitlines()[0])
        self.assertIn('var PEnabledValues = []string{\n\t"read",\n\t"exec",\n}\n', text)
        with tempfile.TemporaryDirectory() as d:
            spec_path = pathlib.Path(d, "spec.json")
            out_path = pathlib.Path(d, "enums.gen.go")
            spec_path.write_text(json.dumps(s))
            self.assertEqual(ev.main(["--check", str(spec_path), str(out_path), "P.enabled"]), 1)
            self.assertEqual(ev.main([str(spec_path), str(out_path), "P.enabled"]), 0)
            self.assertEqual(ev.main(["--check", str(spec_path), str(out_path), "P.enabled"]), 0)
            out_path.write_text(text.replace('"exec"', '"jack"'))
            self.assertEqual(ev.main(["--check", str(spec_path), str(out_path), "P.enabled"]), 1)


if __name__ == "__main__":
    unittest.main()
