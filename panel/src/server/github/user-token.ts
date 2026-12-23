import { and, eq } from "drizzle-orm";
import { auth } from "../auth";
import { accounts, db } from "../db";
import { ApiError } from "../rules";

// The signed-in user's GitHub access token, from Better Auth's account API.
// It decrypts the stored token and refreshes it when it has expired. The
// token is returned to the caller in memory only: never logged, never sent
// to the browser.
export async function getUserGithubToken(userId: string, headers: Headers): Promise<string> {
  try {
    const [account] = await db()
      .select({ id: accounts.id })
      .from(accounts)
      .where(and(eq(accounts.userId, userId), eq(accounts.providerId, "github")));
    if (account) {
      const res = await auth().api.getAccessToken({
        body: { accountId: account.id, userId },
        headers,
      });
      if (res?.accessToken) return res.accessToken;
    }
  } catch {
    // No refresh token, or the refresh was refused.
  }
  throw new ApiError(409, "reauth_required");
}
