#!/usr/bin/env python3
"""Regression tests for scripts/openapi-normalize.py.

Run: python3 scripts/openapi_normalize_test.py
"""

import importlib.util
import pathlib
import unittest
from typing import Any

_MOD_PATH = pathlib.Path(__file__).with_name("openapi-normalize.py")
_spec = importlib.util.spec_from_file_location("openapi_normalize", _MOD_PATH)
assert _spec and _spec.loader
norm = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(norm)


def find_null_branches(node: Any) -> list[Any]:
    """Return every residual JSON-null construct: a bare/array null type, or a
    null branch left inside an anyOf/oneOf union."""
    out: list[Any] = []
    if isinstance(node, dict):
        t = node.get("type")
        if t == "null" or (isinstance(t, list) and "null" in t):
            out.append(node)
        for key in ("anyOf", "oneOf"):
            arr = node.get(key)
            if isinstance(arr, list):
                out.extend(b for b in arr if norm.is_null_branch(b))
        for v in node.values():
            out.extend(find_null_branches(v))
    elif isinstance(node, list):
        for item in node:
            out.extend(find_null_branches(item))
    return out


def collapse(d: dict) -> dict:
    norm.collapse_nullable(d)
    return d


class TestCollapseNullable(unittest.TestCase):
    def test_scalar_nullable_union(self):
        d = collapse({"anyOf": [{"type": "string"}, {"type": "null"}]})
        self.assertEqual(d.get("type"), "string")
        self.assertTrue(d.get("nullable"))
        self.assertNotIn("anyOf", d)
        self.assertEqual(find_null_branches(d), [])

    def test_ref_nullable_union(self):
        d = collapse({"anyOf": [{"$ref": "#/components/schemas/Foo"}, {"type": "null"}]})
        self.assertTrue(d.get("nullable"))
        self.assertEqual(d.get("allOf"), [{"$ref": "#/components/schemas/Foo"}])
        self.assertNotIn("anyOf", d)
        self.assertEqual(find_null_branches(d), [])

    def test_type_array_with_null(self):
        d = collapse({"type": ["string", "null"]})
        self.assertEqual(d.get("type"), "string")
        self.assertTrue(d.get("nullable"))
        self.assertEqual(find_null_branches(d), [])

    def test_bare_null_type(self):
        d = collapse({"type": "null"})
        self.assertNotIn("type", d)
        self.assertTrue(d.get("nullable"))
        self.assertEqual(find_null_branches(d), [])

    def test_multi_branch_union_keeps_non_null(self):
        d = collapse({"anyOf": [{"type": "string"}, {"type": "integer"}, {"type": "null"}]})
        self.assertTrue(d.get("nullable"))
        self.assertEqual(d.get("anyOf"), [{"type": "string"}, {"type": "integer"}])
        self.assertEqual(find_null_branches(d), [])

    def test_nested_union_in_property(self):
        # The regression Caliper hit: a null branch nested under properties must
        # also be collapsed (top-down walk reaches it).
        d = collapse(
            {
                "type": "object",
                "properties": {"x": {"anyOf": [{"type": "integer"}, {"type": "null"}]}},
            }
        )
        self.assertEqual(find_null_branches(d), [])
        self.assertTrue(d["properties"]["x"].get("nullable"))


class TestFixScalars(unittest.TestCase):
    def test_exclusive_minimum_number_to_bool(self):
        d = {"type": "integer", "exclusiveMinimum": 0}
        norm.fix_scalars(d)
        self.assertEqual(d["minimum"], 0)
        self.assertIs(d["exclusiveMinimum"], True)

    def test_exclusive_minimum_survives_union_collapse(self):
        # Numeric exclusiveMinimum inside a collapsed union branch must still be
        # fixed by the scalar pass that runs after collapse.
        d = {"anyOf": [{"type": "integer", "exclusiveMinimum": 5}, {"type": "null"}]}
        norm.collapse_nullable(d)
        norm.fix_scalars(d)
        self.assertEqual(d.get("minimum"), 5)
        self.assertIs(d.get("exclusiveMinimum"), True)
        self.assertTrue(d.get("nullable"))

    def test_strips_content_media_type(self):
        d = {"type": "string", "format": "byte", "contentMediaType": "application/octet-stream"}
        norm.fix_scalars(d)
        self.assertNotIn("contentMediaType", d)


class TestNormalizeSpec(unittest.TestCase):
    def _spec(self) -> dict:
        return {
            "openapi": "3.1.0",
            "paths": {
                "/v1/orgs/{org_id}/bots/{slug}": {
                    "get": {
                        "tags": ["bots"],
                        "responses": {
                            "200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Bot"}}}},
                            "default": {
                                "content": {
                                    "application/json": {"schema": {"$ref": "#/components/schemas/ProblemDetails"}},
                                    "application/problem+json": {"schema": {"$ref": "#/components/schemas/ProblemDetails"}},
                                }
                            },
                        },
                    }
                },
                "/v1/chat/stream": {"get": {"tags": ["chat"], "responses": {"200": {"description": "ok"}}}},
            },
            "components": {
                "schemas": {
                    "Bot": {
                        "type": "object",
                        "properties": {"owner": {"anyOf": [{"type": "string"}, {"type": "null"}]}},
                    },
                    "ProblemDetails": {"type": "object"},
                    "Unused": {"type": "object"},
                },
            },
        }

    def test_exclude_paths(self):
        spec = self._spec()
        # Add a second bots-tagged path we want to drop despite the kept tag.
        spec["paths"]["/v1/orgs/{org_id}/bots/{slug}/catalog"] = {
            "get": {"tags": ["bots"], "responses": {"200": {"description": "ok"}}}
        }
        out = norm.normalize_spec(spec, {"bots"}, ("/v1/orgs/{org_id}/bots/{slug}/catalog",))
        assert "/v1/orgs/{org_id}/bots/{slug}/catalog" not in out["paths"]
        assert "/v1/orgs/{org_id}/bots/{slug}" in out["paths"]  # exact match: sibling kept

    def test_exclude_operations(self):
        spec = self._spec()
        # Add a sibling write operation on the kept path that we want to drop
        # while keeping the path's read operation.
        spec["paths"]["/v1/orgs/{org_id}/bots/{slug}"]["post"] = {
            "tags": ["bots"],
            "operationId": "create_bot",
            "responses": {"200": {"description": "ok"}},
        }
        spec["paths"]["/v1/orgs/{org_id}/bots/{slug}"]["get"]["operationId"] = "get_bot"
        out = norm.normalize_spec(spec, {"bots"}, (), ("create_bot",))
        path = out["paths"]["/v1/orgs/{org_id}/bots/{slug}"]
        assert "get" in path  # read operation kept
        assert "post" not in path  # excluded write operation dropped

    def test_full_normalization(self):
        spec = norm.normalize_spec(self._spec(), {"bots"})
        # No residual null branches anywhere.
        self.assertEqual(find_null_branches(spec), [])
        # Only the bots-tagged path survives.
        self.assertEqual(list(spec["paths"].keys()), ["/v1/orgs/{org_id}/bots/{slug}"])
        # default.application/json dropped; application/problem+json retained.
        default = spec["paths"]["/v1/orgs/{org_id}/bots/{slug}"]["get"]["responses"]["default"]
        self.assertNotIn("application/json", default["content"])
        self.assertIn("application/problem+json", default["content"])
        # Unreferenced schema pruned; referenced ones kept.
        schemas = spec["components"]["schemas"]
        self.assertIn("Bot", schemas)
        self.assertIn("ProblemDetails", schemas)
        self.assertNotIn("Unused", schemas)


class TestFixDiscriminatorProperties(unittest.TestCase):
    """The pass that makes a union discriminator compile under oapi-codegen.

    An OPTIONAL ``const`` discriminator becomes a single-value enum in the
    down-converted spec, which oapi-codegen turns into a named enum type behind
    a pointer — while its own From/Merge helpers assign a bare string to it, so
    the generated file does not compile. Retyping the property to a plain
    required string is what fixes that.
    """

    @staticmethod
    def _member(name, value, required=False):
        schema = {
            "type": "object",
            "properties": {
                "bot_type": {
                    "type": "string",
                    "const": value,
                    "default": value,
                    "title": "Bot Type",
                },
                "field": {"type": "string"},
            },
        }
        if required:
            schema["required"] = ["bot_type"]
        return name, schema

    def _spec(self, **members):
        schemas = dict(members)
        schemas["BotConfig"] = {
            "oneOf": [
                {"$ref": "#/components/schemas/" + n} for n in members
            ],
            "discriminator": {"propertyName": "bot_type"},
        }
        return {"components": {"schemas": schemas}}

    def test_optional_discriminator_flattened_and_required(self):
        n1, s1 = self._member("OpenClawBotConfig", "openclaw")
        n2, s2 = self._member("NativeBotConfig", "native")
        spec = self._spec(**{n1: s1, n2: s2})
        norm.fix_discriminator_properties(spec)
        for name in (n1, n2):
            schema = spec["components"]["schemas"][name]
            prop = schema["properties"]["bot_type"]
            self.assertEqual(prop["type"], "string")
            self.assertNotIn("const", prop)
            self.assertNotIn("enum", prop)
            self.assertNotIn("default", prop)
            self.assertEqual(prop["title"], "Bot Type")  # annotations survive
            self.assertIn("bot_type", schema["required"])

    def test_already_required_discriminator_untouched(self):
        """A required discriminator generates a VALUE field and compiles fine.

        Flattening it would delete the named enum constants the provider uses
        (this is exactly what broke mcp_server_resource.go on the first cut).
        """
        name, schema = self._member("ManagedRemoteCreate", "managed_remote", required=True)
        spec = self._spec(**{name: schema})
        norm.fix_discriminator_properties(spec)
        prop = spec["components"]["schemas"][name]["properties"]["bot_type"]
        self.assertEqual(prop["const"], "managed_remote")

    def test_mapping_only_target_is_rewritten(self):
        """discriminator.mapping may name a schema the branch list does not."""
        name, schema = self._member("MappedOnly", "mapped")
        spec = {"components": {"schemas": {name: schema, "BotConfig": {
            "oneOf": [],
            "discriminator": {
                "propertyName": "bot_type",
                "mapping": {"mapped": "#/components/schemas/MappedOnly"},
            },
        }}}}
        norm.fix_discriminator_properties(spec)
        self.assertIn("bot_type", spec["components"]["schemas"][name]["required"])

    def test_inline_branch_nested_refs_untouched(self):
        """REGRESSION: only a branch that IS a $ref is a union member.

        An inline branch's nested $refs are its property/item types. Collecting
        them recursively would retype a shared schema's same-named property and
        mark it required — corrupting a schema unrelated to the union.
        """
        spec = {
            "components": {
                "schemas": {
                    # Shared, NOT a union member. Happens to have a `bot_type`.
                    "Shared": {
                        "type": "object",
                        "properties": {
                            "bot_type": {"type": "string", "const": "shared"}
                        },
                    },
                    "Union": {
                        "oneOf": [
                            {
                                "type": "object",
                                "properties": {
                                    "nested": {"$ref": "#/components/schemas/Shared"}
                                },
                            }
                        ],
                        "discriminator": {"propertyName": "bot_type"},
                    },
                }
            }
        }
        norm.fix_discriminator_properties(spec)
        shared = spec["components"]["schemas"]["Shared"]
        self.assertEqual(shared["properties"]["bot_type"]["const"], "shared")
        self.assertNotIn("required", shared)


class TestDropAmbiguousDiscriminators(unittest.TestCase):
    """oapi-codegen keeps only one value of a many-to-one discriminator mapping,
    chosen by Go map order, so the generated client is non-deterministic. The
    pass drops exactly those discriminators and leaves one-to-one ones alone."""

    @staticmethod
    def _union(mapping):
        refs = sorted(set(mapping.values()))
        return {
            "oneOf": [{"$ref": r} for r in refs],
            "discriminator": {"propertyName": "kind", "mapping": mapping},
        }

    def test_many_to_one_mapping_is_dropped(self):
        single = "#/components/schemas/Singleton"
        union = self._union({"avatar": single, "model": single, "soul": single,
                             "skill": "#/components/schemas/Skill"})
        spec = {"components": {"schemas": {"View": {
            "type": "object",
            "properties": {"items": {"type": "array", "items": union}},
        }}}}
        dropped = norm.drop_ambiguous_discriminators(spec)
        self.assertNotIn("discriminator", union)
        # The branches survive: the union is still generated, just undispatched.
        self.assertEqual(len(union["oneOf"]), 2)
        self.assertEqual(
            dropped,
            ["/components/schemas/View/properties/items/items "
             "(Singleton: avatar, model, soul)"],
        )

    def test_one_to_one_mapping_is_kept(self):
        union = self._union({"native": "#/components/schemas/Native",
                             "openclaw": "#/components/schemas/OpenClaw"})
        spec = {"components": {"schemas": {"Config": union}}}
        self.assertEqual(norm.drop_ambiguous_discriminators(spec), [])
        self.assertIn("discriminator", union)

    def test_discriminator_without_mapping_is_kept(self):
        union = {"oneOf": [{"$ref": "#/components/schemas/A"}],
                 "discriminator": {"propertyName": "kind"}}
        spec = {"components": {"schemas": {"U": union}}}
        self.assertEqual(norm.drop_ambiguous_discriminators(spec), [])
        self.assertIn("discriminator", union)

    def test_member_property_still_retyped_by_normalize_spec(self):
        """Pass 4 runs first, so a member reached only through the dropped
        mapping still gets its discriminator retyped to a required string."""
        single = "#/components/schemas/Singleton"
        spec = {
            "paths": {"/v": {"get": {"tags": ["t"], "responses": {"200": {
                "description": "ok",
                "content": {"application/json": {"schema": {
                    "$ref": "#/components/schemas/View"}}},
            }}}}},
            "components": {"schemas": {
                "View": {"type": "object", "properties": {"items": {
                    "type": "array",
                    "items": self._union({"avatar": single, "soul": single}),
                }}},
                "Singleton": {"type": "object", "properties": {
                    "kind": {"type": "string", "enum": ["avatar", "soul"]},
                }},
            }},
        }
        norm.normalize_spec(spec, {"t"})
        member = spec["components"]["schemas"]["Singleton"]
        self.assertEqual(member["properties"]["kind"], {"type": "string"})
        self.assertIn("kind", member["required"])
        items = spec["components"]["schemas"]["View"]["properties"]["items"]["items"]
        self.assertNotIn("discriminator", items)


class TestMarkTristate(unittest.TestCase):
    def spec(self, title: dict[str, Any], required: list[str] | None = None) -> dict:
        schema: dict[str, Any] = {"type": "object", "properties": {"title": title}}
        if required is not None:
            schema["required"] = required
        return {"components": {"schemas": {"Update": schema}}}

    def test_optional_nullable_scalar_is_marked(self):
        spec = self.spec({"type": "string", "nullable": True})
        norm.mark_tristate(spec, ("Update.title",))
        prop = spec["components"]["schemas"]["Update"]["properties"]["title"]
        self.assertEqual(prop["x-go-type"], "nullable.Nullable[string]")
        self.assertEqual(prop["x-go-type-import"], {"path": "github.com/oapi-codegen/nullable"})
        self.assertIs(prop["x-omitempty"], True)

    def test_after_full_normalization(self):
        # A 3.1 `anyOf: [string, null]` is collapsed first, then marked.
        spec = {
            "openapi": "3.1.0",
            "paths": {"/x": {"patch": {"tags": ["t"], "requestBody": {"content": {
                "application/json": {"schema": {"$ref": "#/components/schemas/Update"}}}}}}},
            "components": {"schemas": {"Update": {"type": "object", "properties": {
                "title": {"anyOf": [{"type": "string"}, {"type": "null"}]},
            }}}},
        }
        norm.normalize_spec(spec, {"t"}, tristate_fields=("Update.title",))
        prop = spec["components"]["schemas"]["Update"]["properties"]["title"]
        self.assertEqual(prop["x-go-type"], "nullable.Nullable[string]")

    def test_fails_closed(self):
        cases = {
            "required": (self.spec({"type": "string", "nullable": True}, ["title"]), "Update.title"),
            "not nullable": (self.spec({"type": "string"}), "Update.title"),
            "not scalar": (self.spec({"type": "object", "nullable": True}), "Update.title"),
            "no such schema": (self.spec({"type": "string", "nullable": True}), "Missing.title"),
            "no such property": (self.spec({"type": "string", "nullable": True}), "Update.name"),
            "malformed": (self.spec({"type": "string", "nullable": True}), "Update"),
        }
        for name, (spec, field) in cases.items():
            with self.subTest(name), self.assertRaises(SystemExit):
                norm.mark_tristate(spec, (field,))


class TestOmitEmptyFields(unittest.TestCase):
    def test_optional_nullable_object_keeps_its_generated_type(self):
        prop = {"allOf": [{"$ref": "#/components/schemas/Quantities"}], "nullable": True}
        spec = {"components": {"schemas": {"Create": {"properties": {"resources": prop}}}}}
        norm.mark_omitempty(spec, ("Create.resources",))
        self.assertTrue(prop["x-omitempty"])
        self.assertEqual(prop["allOf"], [{"$ref": "#/components/schemas/Quantities"}])
        self.assertNotIn("x-go-type", prop)

    def test_missing_or_required_field_fails_closed(self):
        for field in ("Missing.x", "Create.missing", "Create.name", "invalid"):
            with self.subTest(field=field), self.assertRaises(SystemExit):
                norm.mark_omitempty({"components": {"schemas": {
                    "Create": {"required": ["name"], "properties": {"name": {"type": "string"}}}
                }}}, (field,))


class TestSparseSchemas(unittest.TestCase):
    def test_generated_value_types_preserve_enum_array_object_and_nested_refs(self):
        schemas = {
            "Root": {"required": ["required"], "properties": {
                "value": {"type": "string", "enum": ["auto", "high"], "nullable": True},
                "child": {"allOf": [{"$ref": "#/components/schemas/Child"}], "nullable": True},
                "items": {"type": "array", "items": {"$ref": "#/components/schemas/Child"}, "nullable": True},
                "inline": {"type": "object", "nullable": True, "properties": {
                    "enabled": {"type": "boolean", "nullable": True}}},
                "required": {"type": "string", "nullable": True},
            }},
            "Child": {"properties": {"enabled": {"type": "boolean", "nullable": True}}},
            "Untouched": {"properties": {"value": {"type": "string", "nullable": True}}},
        }
        norm.mark_sparse_schemas({"components": {"schemas": schemas}}, ("Root",))
        self.assertEqual(schemas["SparseRootValue"]["enum"], ["auto", "high"])
        self.assertNotIn("nullable", schemas["SparseRootValue"])
        self.assertEqual(schemas["SparseRootItems"]["items"], {"$ref": "#/components/schemas/Child"})
        for name, key in (("Root", "value"), ("Root", "child"), ("Root", "items"),
                          ("Child", "enabled"), ("SparseRootInline", "enabled")):
            with self.subTest(schema=name, field=key):
                prop = schemas[name]["properties"][key]
                self.assertTrue(prop["x-omitempty"])
                self.assertTrue(prop["x-go-type-skip-optional-pointer"])
                self.assertTrue(prop["x-go-type"].startswith("nullable.Nullable[Sparse"))
                self.assertIn("oneOf", prop)
        self.assertNotIn("x-go-type", schemas["Root"]["properties"]["required"])
        self.assertNotIn("x-go-type", schemas["Untouched"]["properties"]["value"])

    def test_recursive_references_terminate(self):
        spec = {"components": {"schemas": {"Node": {"properties": {
            "next": {"allOf": [{"$ref": "#/components/schemas/Node"}], "nullable": True}
        }}}}}
        norm.mark_sparse_schemas(spec, ("Node", "Node"))
        self.assertEqual(len(spec["components"]["schemas"]), 2)

    def test_missing_root_collision_and_external_reference_fail_closed(self):
        cases = [
            ({}, "Missing"),
            ({"Root": {"properties": {"value": {"type": "string", "nullable": True}}},
              "SparseRootValue": {"type": "string"}}, "Root"),
            ({"Root": {"properties": {"other": {"$ref": "external.json#/Model"}}}}, "Root"),
        ]
        for schemas, root in cases:
            with self.subTest(root=root, schemas=schemas), self.assertRaises(SystemExit):
                norm.mark_sparse_schemas({"components": {"schemas": schemas}}, (root,))


class TestInt64Fields(unittest.TestCase):
    def test_required_and_nullable_integers_get_int64(self):
        # A 3.1 `anyOf: [integer, null]` is collapsed first, then marked; the
        # required list is untouched, so a required-but-nullable field stays so.
        spec = {
            "openapi": "3.1.0",
            "paths": {"/x": {"put": {"tags": ["t"], "requestBody": {"content": {
                "application/json": {"schema": {"$ref": "#/components/schemas/Upsert"}}}}}}},
            "components": {"schemas": {"Upsert": {"type": "object", "required": ["rev", "expected"], "properties": {
                "rev": {"type": "integer"},
                "expected": {"anyOf": [{"type": "integer"}, {"type": "null"}]},
            }}}},
        }
        norm.normalize_spec(spec, {"t"}, int64_fields=("Upsert.rev", "Upsert.expected"))
        schema = spec["components"]["schemas"]["Upsert"]
        self.assertEqual(schema["properties"]["rev"]["format"], "int64")
        self.assertEqual(schema["properties"]["expected"]["format"], "int64")
        self.assertTrue(schema["properties"]["expected"]["nullable"])
        self.assertEqual(schema["required"], ["rev", "expected"])

    def test_fails_closed(self):
        props = {"s": {"type": "string"}, "i32": {"type": "integer", "format": "int32"}, "i": {"type": "integer"}}
        for field in ("Missing.i", "S.missing", "S.s", "S.i32", "invalid"):
            with self.subTest(field=field), self.assertRaises(SystemExit):
                norm.mark_int64({"components": {"schemas": {"S": {"properties": dict(props)}}}}, (field,))


if __name__ == "__main__":
    unittest.main()
