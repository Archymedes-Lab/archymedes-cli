"""
Electromagnetic Wave Simulation
================================
Time-dependent simulation of electric and magnetic fields propagating as a wave.
Uses a Gaussian pulse traveling along the z-axis (1D case).
Visualizes E-field and B-field plots using ASCII output.
"""

import numpy as np
import os

# Simple ASCII plotter
def ascii_plot(z, E, title):
    """Generate a simple ASCII plot of E field magnitude vs position."""
    y_min, y_max = E.min(), E.max()
    if y_max - y_min == 0:
        scale = 1.0
    else:
        scale = (y_max - y_min) / 20.0  # 20 characters wide
    lines = []
    for i, val in enumerate(E):
        x = int(i / len(z) * 80)
        y = int((val - y_min) * scale)
        if y >= 0:
            lines.append(f'|{val:6.2f}|' if abs(val) > 0.01 else f'{val:6.2f}')
    header = f"Electric Field |E(z)| at t = {title.split()[1]} ns"
    header += "\nz (m)\t|E(z)| (arb. units)"
    header += "-" * 35 + "\n"
    for j, line in enumerate(lines):
        header += f"{j}\t{line}\n"
    return header


def simulate_electric_magnetic_fields():
    """
    Simulate a time-dependent electromagnetic wave (Gaussian pulse)
    propagating along the z-axis.
    
    Electric field: E(z,t) = E0 * exp(-((z - v*t)^2) / (2*sigma^2)) * cos(k*z - omega*t)
    Magnetic field: B(z,t) = B0 * exp(-((z - v*t)^2) / (2*sigma^2)) * sin(k*z - omega*t)
    where v = c (speed of light), k = omega/c (wave number), sigma is spatial width.
    """
    # Parameters
    c = 299792458  # speed of light m/s
    v = c  # phase velocity (non-relativistic approximation for simplicity)
    omega = 2 * np.pi * 5e9  # angular frequency (5 GHz)
    k = omega / c  # wave number
    
    # Spatial resolution and domain
    N = 200  # reduced grid points for faster execution
    L = 20 * c / v  # total length (10 wavelengths)
    dz = L / N
    z = np.linspace(0, L, N)
    t_max = 30 * c / v  # simulate for ~100 ns
    dt = 1e-9  # time step (ns)
    t = np.arange(0, t_max, dt)
    
    # Amplitude parameters
    E0 = 1.0  # peak electric field strength (arbitrary units)
    B0 = E0 / v  # relation: |E| = c|B|
    sigma = 2.0 * dz  # spatial width of the pulse
    
    # Compute fields
    phase = k * z - omega * t
    
    # Electric field (cosine-like, leading edge)
    E = E0 * np.exp(-((z - v * t) ** 2) / (2 * sigma ** 2)) * np.cos(phase)
    
    # Magnetic field (sine-like, shifted by pi/2)
    B = B0 * np.exp(-((z - v * t) ** 2) / (2 * sigma ** 2)) * np.sin(phase)
    
    return z, t, E, B


def plot_wave(z, t, E, B):
    """Save E and B field data to ASCII files."""
    try:
        import matplotlib
        matplotlib.use('Agg')
        import matplotlib.pyplot as plt
        
        fig, axes = plt.subplots(2, 1, figsize=(12, 8))
        
        # Electric field magnitude vs position (at a fixed time)
        ax1 = axes[0]
        mid_idx = len(t) // 2
        t_mid = t[mid_idx]
        E_at_t = E[:, mid_idx]
        ax1.plot(z, np.abs(E_at_t), label=f'|E(z)| at t = {t_mid:.1f} ns')
        ax1.set_xlabel('Position z (m)')
        ax1.set_ylabel('Electric Field Magnitude')
        ax1.set_title(f'Electric Field |E(z)| at t = {t_mid:.1f} ns')
        ax1.legend()
        ax1.grid(True, alpha=0.3)
        
        # Magnetic field magnitude vs position (at a fixed time)
        ax2 = axes[1]
        B_at_t = B[:, mid_idx]
        ax2.plot(z, np.abs(B_at_t), label=f'|B(z)| at t = {t_mid:.1f} ns')
        ax2.set_xlabel('Position z (m)')
        ax2.set_ylabel('Magnetic Field Magnitude')
        ax2.set_title(f'Magnetic Field |B(z)| at t = {t_mid:.1f} ns')
        ax2.legend()
        ax2.grid(True, alpha=0.3)
        
        plt.tight_layout()
        plt.savefig('/home/chris/archymedes-cli/field_simulation/electric_magnetic_wave.png', dpi=150)
        print("Plot saved to field_simulation/electric_magnetic_wave.png")
    except ImportError:
        # Fallback: create ASCII visualizations
        print("matplotlib not available - generating ASCII visualizations")
        ascii_E = ascii_plot(z, E, f'Electric Field |E(z)| at t = {t_mid:.1f} ns')
        ascii_B = ascii_plot(z, B, f'Magnetic Field |B(z)| at t = {t_mid:.1f} ns')
        with open('/home/chris/archymedes-cli/field_simulation/ascii_e_field.txt', 'w') as f:
            f.write(ascii_E)
        with open('/home/chris/archymedes-cli/field_simulation/ascii_b_field.txt', 'w') as f:
            f.write(ascii_B)
    finally:
        plt.close()


def main():
    print("Starting electromagnetic wave simulation...")
    z, t, E, B = simulate_electric_magnetic_fields()
    print(f"Simulated {len(z)} positions and {len(t)} time steps.")
    print(f"Speed of light: {c/1e9:.1f} GHz")
    print(f"Angular frequency: {omega/(2*np.pi)*1e9:.1f} GHz")
    print(f"Wavelength: {c/omega:.2f} m")
    
    plot_wave(z, t, E, B)
    print("Simulation complete. ASCII plots saved to field_simulation/ directory.")


if __name__ == '__main__':
    main()
