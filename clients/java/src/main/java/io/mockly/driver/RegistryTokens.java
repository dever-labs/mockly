package io.mockly.driver;

import java.net.InetAddress;
import java.net.UnknownHostException;
import java.util.LinkedHashMap;
import java.util.Locale;
import java.util.Map;
import java.util.regex.Pattern;

/**
 * The {@code MOCKLY_REGISTRY_TOKEN_<HOST>} environment variables mockly reads registry
 * bearer tokens from.
 */
public final class RegistryTokens {
    private static final Pattern HOSTNAME = Pattern.compile(
            "^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$");
    private static final Pattern IPV6_CHARS = Pattern.compile("^[0-9A-Fa-f:.]+$");

    private RegistryTokens() { }

    /**
     * Returns the environment variable mockly reads {@code host}'s token from:
     * {@code MOCKLY_REGISTRY_TOKEN_} followed by the host upper-cased, with {@code .} written
     * as {@code _}, {@code -} as {@code __} and the {@code :} before a port as {@code ___}
     * (a bracketed IPv6 address becomes {@code _} and its 32 hex digits). A trailing dot and
     * leading zeros of the port are dropped first, as mockly does; for example
     * {@code localhost:5000} is {@code MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000}.
     *
     * @param host a registry {@code host[:port]}
     * @return the variable name
     * @throws IllegalArgumentException if {@code host} is not a {@code host[:port]}
     */
    public static String envVarName(String host) {
        String h = host.trim();
        IllegalArgumentException invalid =
                new IllegalArgumentException("invalid registry host \"" + host + "\" (want host[:port])");
        String name;
        String port = null;
        if (h.startsWith("[")) {
            int end = h.indexOf(']');
            if (end < 0) throw invalid;
            String addr = h.substring(1, end);
            if (!IPV6_CHARS.matcher(addr).matches() || !addr.contains(":")) throw invalid;
            byte[] bytes;
            try {
                bytes = InetAddress.getByName(addr).getAddress();
            } catch (UnknownHostException e) {
                throw invalid;
            }
            if (bytes.length == 4) { // an IPv4-mapped address, which Java turns into IPv4
                byte[] mapped = new byte[16];
                mapped[10] = (byte) 0xff;
                mapped[11] = (byte) 0xff;
                System.arraycopy(bytes, 0, mapped, 12, 4);
                bytes = mapped;
            }
            StringBuilder hex = new StringBuilder("_");
            for (byte b : bytes) hex.append(String.format(Locale.ROOT, "%02X", b));
            name = hex.toString();
            String rest = h.substring(end + 1);
            if (!rest.isEmpty()) {
                if (!rest.startsWith(":")) throw invalid;
                port = rest.substring(1);
            }
        } else {
            String hostname = h;
            int i = h.lastIndexOf(':');
            if (i >= 0) {
                hostname = h.substring(0, i);
                port = h.substring(i + 1);
            }
            if (hostname.endsWith(".")) hostname = hostname.substring(0, hostname.length() - 1);
            if (hostname.length() > 253 || !HOSTNAME.matcher(hostname).matches()) throw invalid;
            name = hostname.toUpperCase(Locale.ROOT).replace("-", "__").replace(".", "_");
        }
        String suffix = "";
        if (port != null) {
            if (!port.matches("[0-9]{1,5}")) throw invalid;
            int n = Integer.parseInt(port);
            if (n < 1 || n > 65535) throw invalid;
            suffix = "___" + n;
        }
        return "MOCKLY_REGISTRY_TOKEN_" + name + suffix;
    }

    /**
     * Maps registry host to token into environment variables. Errors name the host, never
     * the token.
     *
     * @param tokens registry host to token
     * @return variable name to token
     */
    public static Map<String, String> toEnv(Map<String, String> tokens) {
        Map<String, String> env = new LinkedHashMap<>();
        Map<String, String> seen = new LinkedHashMap<>();
        for (Map.Entry<String, String> e : tokens.entrySet()) {
            String name = envVarName(e.getKey());
            if (seen.containsKey(name)) {
                throw new IllegalArgumentException("registry hosts \"" + seen.get(name) + "\" and \""
                        + e.getKey() + "\" are the same registry");
            }
            seen.put(name, e.getKey());
            env.put(name, e.getValue());
        }
        return env;
    }
}
