#!/usr/bin/env python3
# Copyright 2026 Adobe. All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""Compares this client with the Cruise Control that Koperator runs. See ../AGENTS.md.

Everything comes from the jar in the image of Cruise Control: the OpenAPI document that its build generates,
and the compiled classes for the values that the document does not list.

Usage: python3 -I hack/crosscheck.py [<image> | <cruise-control.jar>]
"""
import glob
import json
import os
import re
import struct
import subprocess
import sys
import tempfile
import zipfile

MODULE = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
PKG = os.path.join(MODULE, "pkg")
TYPES_GO = os.path.join(MODULE, "..", "..", "..", "..", "api", "v1beta1", "kafkacluster_types.go")
JAR_IN_IMAGE = "/opt/cruise-control/cruise-control/build/libs/cruise-control.jar"
JAVA_PACKAGE = "com/linkedin/kafka/cruisecontrol/"

# Deliberately not supported.
SKIPPED_ENDPOINTS = {"permissions"}
# Parameters that the client has and the server does not accept. Both are empty unless the caller sets them.
ACCEPTED_EXTRA = {"remove_disks": {"doAs", "get_response_schema"}}
# Booleans that the client must be able to leave unset although they have no default in the document.
MUST_BE_POINTER = {"min_isr_based_concurrency_adjustment"}
# Response fields that the client has and the document does not: the web server sends them for its own errors.
ACCEPTED_FIELDS = {"APIError": {"message", "servlet", "url", "status"}}
# Client enum -> server enum, for the values that the document does not list. "$" is a nested class.
ENUMS = {
    "ProvisionerState": "detector/ProvisionerState$State",
}
# Client enum -> directories of the server with one concrete class for each value, and the suffix of its name.
CLASSES = {
    "Goal": (("analyzer/goals", "analyzer/kafkaassigner"), "Goal"),
    "ReplicaMovementStrategy": (("executor/strategy",), "Strategy"),
}

findings = []


def report(line):
    if line not in findings:
        findings.append(line)
        print(line)


def jar_path(argument, directory):
    if argument and os.path.isfile(argument):
        return argument
    image = argument
    if not image:
        with open(TYPES_GO, encoding="utf-8") as f:
            image = re.search(r'DefaultCruiseControlImage = "([^"]+)"', f.read())[1]
    print("image:", image)
    container = subprocess.check_output(["docker", "create", "--platform", "linux/amd64", image], text=True).strip()
    try:
        path = os.path.join(directory, "cruise-control.jar")
        subprocess.check_call(["docker", "cp", f"{container}:{JAR_IN_IMAGE}", path], stdout=subprocess.DEVNULL)
        return path
    finally:
        subprocess.check_call(["docker", "rm", container], stdout=subprocess.DEVNULL)


def parse_class(data):
    """Returns whether a compiled class is concrete, and the names of its enum constants."""
    pool, index, offset = {}, 1, 10
    sizes = {3: 4, 4: 4, 5: 8, 6: 8, 7: 2, 8: 2, 9: 4, 10: 4, 11: 4, 12: 4, 15: 3, 16: 2, 17: 4, 18: 4, 19: 2, 20: 2}
    while index < struct.unpack_from(">H", data, 8)[0]:
        tag = data[offset]
        offset += 1
        if tag == 1:
            length = struct.unpack_from(">H", data, offset)[0]
            pool[index] = data[offset + 2:offset + 2 + length].decode("utf-8", "replace")
            offset += 2 + length
        else:
            offset += sizes[tag]
        index += 2 if tag in (5, 6) else 1
    access, _, _, interfaces = struct.unpack_from(">HHHH", data, offset)
    offset += 8 + 2 * interfaces
    constants = set()
    count = struct.unpack_from(">H", data, offset)[0]
    offset += 2
    for _ in range(count):
        flags, name, _, attributes = struct.unpack_from(">HHHH", data, offset)
        offset += 8
        for _ in range(attributes):
            offset += 6 + struct.unpack_from(">I", data, offset + 2)[0]
        if flags & 0x4000:  # ACC_ENUM
            constants.add(pool[name])
    return not access & 0x0600, constants  # ACC_INTERFACE | ACC_ABSTRACT


go_source = {}
for path in glob.glob(PKG + "/*/*.go"):
    if not path.endswith("_test.go"):
        with open(path, encoding="utf-8") as f:
            go_source[path] = f.read()
everything = "\n".join(go_source.values())
structs = dict(re.findall(r"^type (\w+) struct \{\n(.*?)^\}", everything, re.M | re.S))


def fields(name, tag):
    """The fields of a struct, with those of its embedded structs: {key: (Go type, tag options)}."""
    result = {}
    for line in structs[name].split("\n"):
        match = re.match(r'\s*\w+\s+(\S+)\s+`[^`]*?\b%s:"([^,"]+)([^"]*)"' % tag, line)
        embedded = re.fullmatch(r"\s*(?:types\.)?(\w+)", line)
        if match and match[2] != "-":
            result[match[2]] = (match[1].replace("types.", ""), match[3])
        elif embedded and embedded[1] in structs:
            result.update(fields(embedded[1], tag))
    return result


def client_values(enum):
    """The names of the values of a client enum, or an empty set if the type is no enum."""
    values = set()
    for text in go_source.values():
        method = re.search(r"^func \(\w+ \*?%s\) String\(\) string.*?^\}" % enum, text, re.M | re.S)
        if method:
            values |= set(re.findall(r'"([^"]+)"', method[0]))
            for constant in re.findall(r"return (\w+)$", method[0], re.M):
                values |= set(re.findall(r'\b%s\s*=\s*"([^"]+)"' % constant, text))
        values |= set(re.findall(r'^\s*\w+\s+%s\s*=\s*"([^"]+)"' % enum, text, re.M))
    return values - {"Undefined", "UndefinedGoal"}


def compare_values(where, enum, theirs):
    normal = {v.replace("_", "").upper(): v for v in theirs}
    ours = {v.replace("_", "").upper(): v for v in client_values(enum)}
    missing = sorted(normal[k] for k in normal.keys() - ours.keys())
    extra = sorted(ours[k] for k in ours.keys() - normal.keys())
    if missing or extra:
        report(f"{where} ({enum}): server only {missing}, client only {extra}")


def kind(go_type):
    go_type = go_type.lstrip("*")
    named = re.search(r"^type %s (map\[|\[\])" % re.escape(go_type), everything, re.M)
    if named or go_type.startswith(("[]", "map[")):
        return "array"
    if go_type == "bool":
        return "boolean"
    if re.fullmatch(r"u?int\d*", go_type):
        return "integer"
    if go_type.startswith("float"):
        return "number"
    return None


with tempfile.TemporaryDirectory() as temporary:
    jar = zipfile.ZipFile(jar_path(sys.argv[1] if len(sys.argv) > 1 else None, temporary))
    spec = json.loads(jar.read("webroot/openapi.json"))
    classes = {n[len(JAVA_PACKAGE):-6]: parse_class(jar.read(n))
               for n in jar.namelist() if n.startswith(JAVA_PACKAGE) and n.endswith(".class")}

schemas = spec["components"]["schemas"]
operations = {path.rsplit("/", 1)[1]: next(iter(ops.items())) for path, ops in spec["paths"].items()}

# EndpointAddBroker -> add_broker, the path of the server.
endpoints = {name: value.lower() for name, value in
             re.findall(r'(Endpoint\w+)\s+types\.APIEndpoint = "(\w+)"', everything)}
methods = dict(re.findall(r"api\.(Endpoint\w+).*?http\.Method(\w+)", everything, re.S))

print("== endpoints")
for path in sorted(operations.keys() - set(endpoints.values()) - SKIPPED_ENDPOINTS):
    report(f"{path}: not in the client")
for constant, path in sorted(endpoints.items()):
    if path not in operations:
        report(f"{path}: not in the server")
    elif methods.get(constant, "").lower() != operations[path][0]:
        report(f"{path}: the server wants {operations[path][0].upper()}, the client sends {methods.get(constant)}")

seen = set()


def walk(schema, go_type, where):
    """Compares a schema of a response with the Go type that decodes it."""
    go_type = go_type.lstrip("*").replace("types.", "")
    if "$ref" in schema:
        name = schema["$ref"].rsplit("/", 1)[1]
        if (name, go_type) in seen:
            return
        seen.add((name, go_type))
        schema, where = schemas[name], name
    if "enum" in schema:
        compare_values(where, go_type, set(schema["enum"]))
    elif "properties" in schema:
        if go_type not in structs:
            report(f"{where}: the client type {go_type} is no struct")
            return
        ours = {k.lower(): v for k, v in fields(go_type, "json").items()}
        theirs = {k.lower(): (k, v) for k, v in schema["properties"].items()}
        for key in sorted(theirs.keys() - ours.keys()):
            report(f"{where}: {go_type} has no field for {theirs[key][0]}")
        accepted = ACCEPTED_FIELDS.get(go_type, set())
        for key in sorted(ours.keys() - theirs.keys() - accepted):
            report(f"{where}: the server never sends {go_type}.{key}")
        for key in sorted(ours.keys() & theirs.keys()):
            walk(theirs[key][1], ours[key][0], f"{where}.{theirs[key][0]}")
    elif schema.get("type") == "array":
        if go_type.startswith("[]"):
            walk(schema["items"], go_type[2:], where)
        else:
            report(f"{where}: the server sends a list, the client has {go_type}")
    elif "additionalProperties" in schema:
        match = re.fullmatch(r"map\[[\w.]+\](.+)", go_type)
        if match and isinstance(schema["additionalProperties"], dict):
            walk(schema["additionalProperties"], match[1], where)
    else:
        theirs, ours = schema.get("type"), kind(go_type)
        if ours and theirs not in (ours, "object", None) and (theirs, ours) != ("integer", "number"):
            report(f"{where}: the server sends {theirs}, the client has {go_type}")


print("== requests and responses")
for constant, path in sorted(endpoints.items()):
    if path not in operations:
        continue
    request = constant.removeprefix("Endpoint") + "Request"
    _, operation = operations[path]
    theirs = {p["name"]: p["schema"] for p in operation.get("parameters", []) if p["in"] == "query"}
    ours = fields(request, "param")
    for name in sorted(theirs.keys() - ours.keys()):
        report(f"{path}: {request} has no parameter {name}")
    for name in sorted(ours.keys() - theirs.keys() - ACCEPTED_EXTRA.get(path, set())):
        report(f"{path}: the server does not know the parameter {name}")
    for name in sorted(ours.keys() & theirs.keys()):
        schema, (go_type, options) = theirs[name], ours[name]
        if (schema.get("default") is True or name in MUST_BE_POINTER) and go_type == "bool" and "omitempty" in options:
            report(f"{path}: {name} is a bool with omitempty, so false is never sent: use *bool")
        if schema.get("type") in ("boolean", "integer", "number", "array") and kind(go_type) != schema["type"]:
            report(f"{path}: {name} is {schema['type']}, the client has {go_type}")
        values = schema.get("enum") or schema.get("items", {}).get("enum")
        if values:
            compare_values(f"{path}: {name}", go_type.lstrip("*[]"), set(values))

    response = structs.get(constant.removeprefix("Endpoint") + "Response", "")
    result = re.search(r"Result\s+\*?types\.(\w+)", response)
    schema = operation["responses"].get("200", {}).get("content", {}).get("application/json", {}).get("schema")
    if response and result and schema:
        walk(schema, result[1], path)

print("== values from the classes")
for enum, name in ENUMS.items():
    if name not in classes:
        report(f"{enum}: the server has no class {name}")
    else:
        compare_values("classes", enum, classes[name][1])
for enum, (directories, suffix) in CLASSES.items():
    names = {os.path.basename(n) for n, (concrete, _) in classes.items()
             if concrete and os.path.dirname(n) in directories and n.endswith(suffix) and "$" not in n}
    compare_values("classes", enum, names)

print(f"{len(findings)} findings")
sys.exit(1 if findings else 0)
