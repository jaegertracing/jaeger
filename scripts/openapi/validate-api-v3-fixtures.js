#!/usr/bin/env node
// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

'use strict';

const fs = require('node:fs');
const path = require('node:path');
const SwaggerParser = require('@apidevtools/swagger-parser');
const { default: OpenAPIResponseValidator } = require('openapi-response-validator');

const repoRoot = path.resolve(process.argv[2] || '/repo');
const snapshotDir = path.join(
    repoRoot,
    'cmd',
    'jaeger',
    'internal',
    'extension',
    'jaegerquery',
    'internal',
    'apiv3',
    'snapshots',
);
const specPath = path.join(repoRoot, 'idl', 'swagger', 'api_v3', 'query_service.openapi.yaml');
const manifestPath = path.join(__dirname, 'api-v3-fixtures.json');

function readJSON(file) {
    return JSON.parse(fs.readFileSync(file, 'utf8'));
}

function printErrors(file, entry, validationError) {
    console.error(`FAIL ${file} (${entry.method.toUpperCase()} ${entry.path} ${entry.status})`);
    for (const error of validationError.errors || []) {
        const location = error.path || '(root)';
        console.error(`  ${location}: ${error.message} [${error.errorCode}]`);
    }
    if (!validationError.errors) {
        console.error(`  ${validationError.message}`);
    }
}

async function main() {
    const api = await SwaggerParser.parse(specPath);
    const manifest = readJSON(manifestPath);
    const fixtures = fs
        .readdirSync(snapshotDir)
        .filter((file) => file.endsWith('.json'))
        .sort();

    const missingMappings = fixtures.filter((file) => !(file in manifest));
    const missingFixtures = Object.keys(manifest).filter((file) => !fixtures.includes(file));

    if (missingMappings.length > 0) {
        console.error(`Fixtures without an OpenAPI mapping in ${manifestPath}:`);
        for (const file of missingMappings) {
            console.error(`  ${file}`);
        }
    }
    if (missingFixtures.length > 0) {
        console.error(`Mappings without a fixture in ${snapshotDir}:`);
        for (const file of missingFixtures) {
            console.error(`  ${file}`);
        }
    }
    if (missingMappings.length > 0 || missingFixtures.length > 0) {
        process.exitCode = 1;
        return;
    }

    let failed = false;
    for (const file of fixtures) {
        const entry = manifest[file];
        const operation = api.paths?.[entry.path]?.[entry.method];
        if (!operation) {
            console.error(`FAIL ${file}: ${entry.method.toUpperCase()} ${entry.path} is not in the OpenAPI document`);
            failed = true;
            continue;
        }
        if (!operation.responses?.[entry.status]) {
            console.error(
                `FAIL ${file}: ${entry.method.toUpperCase()} ${entry.path} has no ${entry.status} response in the OpenAPI document`,
            );
            failed = true;
            continue;
        }

        const response = operation.responses[entry.status];
        let responses = operation.responses;
        if (entry.responseSchema) {
            responses = {
                [entry.status]: {
                    description: response.description,
                    content: {
                        'application/json': {
                            schema: entry.responseSchema,
                        },
                    },
                },
            };
        }
        const validator = new OpenAPIResponseValidator({
            components: api.components,
            definitions: api.definitions,
            responses,
        });
        const body = readJSON(path.join(snapshotDir, file));
        const validationError = validator.validateResponse(entry.status, body);
        if (validationError) {
            printErrors(file, entry, validationError);
            failed = true;
        } else {
            console.log(`ok ${file}`);
        }
    }

    if (failed) {
        process.exitCode = 1;
    }
}

main().catch((error) => {
    console.error(error);
    process.exitCode = 1;
});
