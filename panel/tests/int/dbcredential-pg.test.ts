import postgres from "postgres";
import { afterAll, describe, expect, it } from "vitest";
import { generatePassword, scramVerifier } from "../../src/web/lib/dbcredential";

// A verifier made by the browser code is accepted by a real Postgres, and
// a wrong password is refused. The role is made with the verifier as its
// PASSWORD (Postgres stores a SCRAM string as given) and logged in over TCP.

const url = new URL(process.env.TEST_DATABASE_URL ?? "");
const role = `ix_tw${Math.random().toString(16).slice(2, 12)}`;
const admin = postgres(url.toString(), { max: 1 });

const login = (password: string) =>
  postgres({
    host: url.hostname,
    port: Number(url.port || 5432),
    database: url.pathname.slice(1),
    username: role,
    password,
    max: 1,
    connect_timeout: 5,
  });

afterAll(async () => {
  await admin.unsafe(`DROP ROLE IF EXISTS ${role}`);
  await admin.end();
});

describe("browser SCRAM verifier against a real Postgres", () => {
  it("logs in with the generated password and refuses another", async () => {
    const pw = generatePassword();
    const verifier = await scramVerifier(pw);
    await admin.unsafe(`CREATE ROLE ${role} LOGIN PASSWORD '${verifier}'`);

    const good = login(pw);
    const [row] = await good`select current_user as u`;
    expect(row?.u).toBe(role);
    await good.end();

    const bad = login(generatePassword());
    await expect(bad`select 1`).rejects.toThrow();
    await bad.end({ timeout: 1 }).catch(() => {});
  });
});
